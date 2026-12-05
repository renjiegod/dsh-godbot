// Package computer runs the opted-in remote computer endpoint over the Godbot relay.
package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
	"golang.org/x/sys/unix"
)

type Host struct {
	dir         string
	account     *user.User
	link        *link.HostLink
	trust       *link.Registry
	control     *net.UnixListener
	lock        *os.File
	cancel      context.CancelFunc
	done        sync.Once
	accountDone chan struct{}

	mu               sync.Mutex
	closed           bool
	stopping         string // a local service disable has sealed admission
	stopUntil        time.Time
	config           config
	sessions         map[string]*session
	terminalClosures sync.WaitGroup
}

type Options struct {
	Home  string
	Relay string
	Name  string
}

func DefaultHome() (string, error) {
	if home := os.Getenv("GODBOT_COMPUTER_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "godbot-computer-host"), err
}

func openControl(path string) (*net.UnixListener, error) {
	listen := func() (*net.UnixListener, error) {
		return net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	}
	socket, err := listen()
	if !errors.Is(err, syscall.EADDRINUSE) {
		return socket, err
	}
	before, statErr := os.Lstat(path)
	if statErr != nil || !ownedSocket(before) {
		return nil, err
	}
	active, probe := net.DialTimeout("unix", path, time.Second)
	if probe == nil {
		_ = active.Close()
		return nil, errors.New("a computer host is already using this directory")
	}
	after, statErr := os.Lstat(path)
	if !errors.Is(probe, syscall.ECONNREFUSED) || statErr != nil || !os.SameFile(before, after) {
		return nil, err
	}
	if err := os.Remove(path); err != nil {
		return nil, err
	}
	return listen()
}

func ownedSocket(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid() && info.Mode()&os.ModeSocket != 0
}

// Start opens a local owner-only control socket and a relay connection. A new
// host starts with an empty trust registry and no granted access.
func Start(ctx context.Context, opts Options) (*Host, error) {
	if opts.Home == "" {
		home, err := DefaultHome()
		if err != nil {
			return nil, err
		}
		opts.Home = home
	}
	dir, err := filepath.Abs(opts.Home)
	if err != nil {
		return nil, err
	}
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	lockFD, err := unix.Open(filepath.Join(dir, ".godbot-host.lock"), unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(lockFD), "computer host lock")
	ok := false
	defer func() {
		if !ok {
			lock.Close()
		}
	}()
	info, err := lock.Stat()
	if err != nil {
		return nil, err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || !info.Mode().IsRegular() || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe computer host lock file")
	}
	if err := unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.New("a computer host is already using this directory")
	}
	path, err := socketPath(dir)
	if err != nil {
		return nil, err
	}
	socket, err := openControl(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ok {
			socket.Close()
		}
	}()
	if err := os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	cfg, err := load(dir, opts.Relay, opts.Name)
	if err != nil {
		return nil, err
	}
	account, err := user.Current()
	if err != nil {
		return nil, err
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		account.HomeDir = home
	}
	h := &Host{dir: dir, account: account, control: socket, lock: lock, config: cfg, sessions: make(map[string]*session)}
	if err := h.config.save(h.dir); err != nil {
		return nil, err
	}
	h.trust = link.NewRegistry(cfg.devices, h.saveControllers, nil)
	h.link, err = link.NewHostLink(link.HostOptions{
		URL: cfg.relay, Identity: cfg.identity, AccessToken: cfg.token, Name: &cfg.name,
		Admits: h.trust.Admits, Authorize: h.trust.Authorize, Handle: h.remote, OnTunnelClosed: h.disconnected,
	})
	if err != nil {
		return nil, err
	}
	ctx, h.cancel = context.WithCancel(ctx)
	h.link.Start(ctx)
	go h.serveControl()
	go h.expireSessions(ctx)
	h.accountDone = make(chan struct{})
	go h.serveAccount(ctx)
	ok = true
	return h, nil
}

func (h *Host) WaitOnline(ctx context.Context) error { return h.link.WaitOnline(ctx) }

// Close stops accepting control requests and closes all approved sessions.
func (h *Host) Close() {
	h.done.Do(func() {
		h.mu.Lock()
		h.closed = true
		for _, s := range h.sessions {
			h.end(s, "host_stopped")
		}
		h.mu.Unlock()
		h.cancel()
		h.control.Close()
		h.link.Stop()
		<-h.accountDone
		h.terminalClosures.Wait()
		h.lock.Close()
	})
}

func (h *Host) saveControllers(proposed []link.PairedDevice) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("the computer host is stopping")
	}
	before := h.config.devices
	h.config.devices = append([]link.PairedDevice{}, proposed...)
	if err := h.config.save(h.dir); err != nil {
		h.config.devices = before
		return err
	}
	return nil
}

func (h *Host) hello() map[string]any {
	osName := "Linux"
	if runtime.GOOS == "darwin" {
		osName = "macOS"
	}
	return map[string]any{"kind": "computer", "version": 1, "name": h.config.name, "os": osName,
		"account": h.account.Username, "desktop": false, "control": false, "terminal": true, "desktopReason": "No graphical session"}
}

type controlRequest struct {
	Method string   `json:"method"`
	Args   []string `json:"args"`
}

type controlReply struct {
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Message string `json:"message,omitempty"`
	Code    string `json:"code,omitempty"`
}

func (h *Host) serveControl() {
	slots := make(chan struct{}, 16)
	for {
		c, err := h.control.AcceptUnix()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			line := bufio.NewScanner(c)
			var req controlRequest
			if !line.Scan() || json.Unmarshal(line.Bytes(), &req) != nil {
				return
			}
			result, err := h.manage(req)
			reply := controlReply{OK: err == nil, Result: result}
			if err != nil {
				reply.Message = err.Error()
				if errors.Is(err, errComputerBusy) {
					reply.Code = "COMPUTER_BUSY"
				}
			}
			_ = json.NewEncoder(c).Encode(reply)
		}()
	}
}

// Local asks only the private Unix management socket. The relay never exposes it.
func Local(home, method string, args []string) (json.RawMessage, error) {
	if home == "" {
		var err error
		home, err = DefaultHome()
		if err != nil {
			return nil, err
		}
	}
	dir, err := filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	path, err := socketPath(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !ownedSocket(info) || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe computer host control socket")
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(c).Encode(controlRequest{Method: method, Args: args}); err != nil {
		return nil, err
	}
	line := bufio.NewScanner(c)
	line.Buffer(make([]byte, 1024), 256<<10)
	var reply struct {
		OK      bool            `json:"ok"`
		Result  json.RawMessage `json:"result"`
		Message string          `json:"message"`
		Code    string          `json:"code"`
	}
	if !line.Scan() || json.Unmarshal(line.Bytes(), &reply) != nil {
		return nil, errors.New("invalid computer host response")
	}
	if !reply.OK {
		if reply.Code == "COMPUTER_BUSY" {
			return nil, errComputerBusy
		}
		return nil, errors.New(reply.Message)
	}
	return reply.Result, nil
}

func (h *Host) manage(req controlRequest) (any, error) {
	result := map[string]any{"ok": true}
	var id, scope string
	if len(req.Args) > 0 {
		id = req.Args[0]
	}
	if len(req.Args) > 1 {
		scope = req.Args[1]
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return nil, errors.New("the computer host is stopping")
	}
	switch req.Method {
	case "prepare-stop", "cancel-stop":
		return result, h.serviceStop(req.Method, id)
	case "pair":
		h.mu.Lock()
		stopping := h.stopPending(time.Now())
		h.mu.Unlock()
		if stopping {
			return nil, errors.New("the computer host is being disabled")
		}
		code, expires, err := h.trust.OpenPairing()
		if err != nil {
			return nil, err
		}
		offer := linkproto.PairingOffer{Server: h.config.relay, HostDeviceID: h.config.identity.DeviceID,
			HostKey: h.config.identity.PublicKey, Code: code, Name: h.config.name}
		return map[string]any{"uri": linkproto.MachinePairingURI(offer), "expiresAt": expires.UnixMilli()}, nil
	case "cancel-pair":
		h.trust.ClosePairing()
		return result, nil
	case "status":
		view := h.hello()
		view["deviceId"], view["relay"] = h.config.identity.DeviceID, h.config.relay
		view["fingerprint"], _ = linkproto.IdentityFingerprint(h.config.identity.PublicKey)
		view["status"] = h.link.Status()
		h.mu.Lock()
		view["busy"] = h.terminalsBusy(time.Now())
		h.mu.Unlock()
		return view, nil
	case "revoke":
		removed, revokeErr := h.trust.Revoke(id)
		if revokeErr != nil {
			return nil, revokeErr
		}
		if !removed {
			return nil, errors.New("unknown paired controller")
		}
		h.link.Disconnect(id)
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil, errors.New("the computer host is stopping")
		}
		var closing []<-chan struct{}
		for _, s := range h.sessions {
			if s.peer.DeviceID == id {
				if done := h.end(s, "controller_revoked"); done != nil {
					closing = append(closing, done)
				}
			}
		}
		delete(h.config.grants, id)
		h.config.devices = slices.DeleteFunc(h.config.devices, func(d link.PairedDevice) bool { return d.DeviceID == id })
		err := h.config.save(h.dir)
		h.mu.Unlock()
		for _, done := range closing {
			<-done
		}
		return result, err
	}

	h.mu.Lock()
	var work []<-chan struct{}
	defer func() {
		h.mu.Unlock()
		for _, done := range work {
			<-done
		}
	}()
	if h.closed {
		return nil, errors.New("the computer host is stopping")
	}
	h.collect(time.Now())
	switch req.Method {
	case "history":
		return slices.Clone(h.config.history), nil
	case "controllers":
		rows := []any{}
		for _, controller := range h.trust.List() {
			fp, _ := linkproto.IdentityFingerprint(controller.IdentityKey)
			rows = append(rows, map[string]any{"deviceId": controller.DeviceID, "name": controller.Name, "fingerprint": fp,
				"pairedAt": controller.PairedAt, "lastSeen": controller.PairedAt, "grants": append([]string{}, h.config.grants[controller.DeviceID]...)})
		}
		return rows, nil
	case "sessions":
		rows := []any{}
		for _, s := range h.sessions {
			if s.live() {
				view := s.view()
				view["deviceId"], view["account"] = s.peer.DeviceID, h.account.Username
				for _, d := range h.trust.List() {
					if d.DeviceID == s.peer.DeviceID {
						view["controller"] = d.Name
					}
				}
				rows = append(rows, view)
			}
		}
		return rows, nil
	case "grant", "ungrant":
		if (scope != "terminal" && req.Method == "grant") || (scope != "terminal" && scope != "desktop.view" && scope != "desktop.control") {
			return nil, errors.New("choose an available access scope")
		}
		if !slices.ContainsFunc(h.trust.List(), func(d link.PairedDevice) bool { return d.DeviceID == id }) {
			return nil, errors.New("unknown paired controller")
		}
		previous := h.config.grants[id]
		next := append([]string{}, previous...)
		if req.Method == "grant" && !slices.Contains(next, scope) {
			next = append(next, scope)
		}
		if req.Method == "ungrant" {
			next = slices.DeleteFunc(next, func(grant string) bool {
				return grant == scope || scope == "desktop.view" && grant == "desktop.control"
			})
		}
		h.config.grants[id] = next
		if err := h.config.save(h.dir); err != nil {
			h.config.grants[id] = previous
			return nil, err
		}
		if req.Method == "ungrant" && scope == "terminal" {
			for _, s := range h.sessions {
				if s.peer.DeviceID == id {
					if done := h.end(s, "scope_revoked"); done != nil {
						work = append(work, done)
					}
				}
			}
		}
		return map[string]any{"deviceId": id, "grants": next}, nil
	case "approve", "deny", "stop":
		s := h.sessions[id]
		if s == nil {
			return nil, errors.New("unknown session")
		}
		if req.Method == "stop" {
			if done := h.end(s, "owner_stopped"); done != nil {
				work = append(work, done)
			}
			return result, nil
		}
		if s.state != "pending" {
			return nil, errors.New("session is no longer awaiting approval")
		}
		if req.Method == "approve" {
			s.state, s.expires = "approved", time.Now().Add(lease)
			h.record(s, "approve")
		} else {
			s.state, s.ended = "denied", time.Now()
			s.reason = "denied"
			s.cancel()
			h.record(s, "deny")
		}
		return s.view(), nil
	default:
		return nil, errors.New("unknown local operation")
	}
}

func (h *Host) record(s *session, event string) {
	h.config.history = append(h.config.history, audit{Time: time.Now().UnixMilli(), DeviceID: s.peer.DeviceID, Mode: "terminal", Event: event})
	h.config.history = h.config.history[max(0, len(h.config.history)-256):]
	if err := h.config.save(h.dir); err != nil {
		fmt.Fprintln(os.Stderr, "could not write computer host audit")
	}
}
