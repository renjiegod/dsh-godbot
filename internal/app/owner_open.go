package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
)

const (
	ownerStatus  = 'S'
	ownerLogin   = 'L'
	ownerDesktop = 'D'
)

type ownerReply struct {
	Origin      string `json:"origin"`
	Version     string `json:"version"`
	BuildID     string `json:"buildId"`
	LoginURL    string `json:"loginURL,omitempty"`
	BrowserPage string `json:"browserPage,omitempty"`
	Error       string `json:"error,omitempty"`
}

// Derive the OS-managed location rather than consulting environment overrides:
// the service manager and the current terminal can start with different values.
var ownerRuntimeRoot = sync.OnceValue(func() string {
	root := fmt.Sprintf("/run/user/%d", os.Geteuid())
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
		if err != nil {
			return "/tmp"
		}
		root = filepath.Clean(strings.TrimSpace(string(out)))
	}
	if err := checkOwnerControlPath(root, os.ModeDir|0o700); err != nil {
		return "/tmp"
	}
	return root
})

// A short hashed directory also supports long GODBOT_HOME paths. The /tmp
// fallback still requires correctly owned, private files before use.
func ownerControlPath(home string) (string, error) {
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(canonical))
	name := fmt.Sprintf("godbot-%d-%x", os.Geteuid(), digest[:12])
	path := filepath.Join(ownerRuntimeRoot(), name, "s")
	if len(path) >= 104 { // macOS is the more restrictive Unix socket address.
		path = filepath.Join("/tmp", name, "s")
	}
	return path, nil
}

func checkOwnerControlPath(path string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint32(os.Geteuid()) != owner.Uid || info.Mode() != mode {
		return errors.New("the local control path is not private to this user")
	}
	return nil
}

// The caller holds the GODBOT_HOME lock, so a leftover socket from a crash
// cannot belong to another live worker for this home.
func listenOwnerControl(home string) (*net.UnixListener, error) {
	path, err := ownerControlPath(home)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := checkOwnerControlPath(dir, os.ModeDir|0o700); err != nil {
		return nil, err
	}
	pages, err := filepath.Glob(filepath.Join(dir, "sign-in-*.html"))
	if err != nil {
		return nil, err
	}
	for _, page := range pages {
		if checkOwnerControlPath(page, 0o600) == nil {
			_ = os.Remove(page)
		}
	}
	if err := checkOwnerControlPath(path, os.ModeSocket|0o600); err == nil {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func serveOwnerControl(ctx context.Context, listener *net.UnixListener, origin, version string, issueLoginURL func() string) {
	ready := ownerReply{Origin: origin, Version: version, BuildID: buildID(version)}
	var clearHandoff func()
	defer func() {
		if clearHandoff != nil {
			clearHandoff()
		}
	}()
	for ctx.Err() == nil {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		if ctx.Err() == nil && ownerPeer(conn) {
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			var request [1]byte
			if _, err := io.ReadFull(conn, request[:]); err == nil && ctx.Err() == nil {
				reply := ready
				switch request[0] {
				case ownerLogin:
					reply.LoginURL = issueLoginURL()
					fallthrough
				case ownerStatus:
					_ = json.NewEncoder(conn).Encode(reply)
				case ownerDesktop:
					if clearHandoff != nil {
						clearHandoff()
					}
					page, err := ownerBrowserPage(filepath.Dir(listener.Addr().String()), issueLoginURL())
					if err != nil {
						reply.Error = "could not prepare the private browser sign-in page"
					} else {
						reply.BrowserPage = page
						expiry := time.AfterFunc(httpapi.OwnerLoginLifetime, func() { os.Remove(page) })
						clearHandoff = func() {
							expiry.Stop()
							_ = os.Remove(page)
						}
					}
					_ = json.NewEncoder(conn).Encode(reply)
				}
			}
		}
		conn.Close()
	}
}

// Open the file path through the desktop launcher. The bearer URL never
// appears in the launcher or browser process arguments.
func ownerBrowserPage(dir, loginURL string) (string, error) {
	file, err := os.CreateTemp(dir, "sign-in-*.html")
	if err != nil {
		return "", err
	}
	_, writeErr := fmt.Fprintf(file, `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=%s"><title>Sign in to Godbot</title>`, html.EscapeString(loginURL))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func ownerPeer(conn *net.UnixConn) bool {
	fd, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var ok bool
	return fd.Control(func(raw uintptr) {
		uid, err := localPeerUID(int(raw))
		ok = err == nil && uid == uint32(os.Geteuid())
	}) == nil && ok
}

func readOwnerControl(ctx context.Context, home string, action byte) (ownerReply, error) {
	var reply ownerReply
	path, err := ownerControlPath(home)
	if err != nil {
		return reply, err
	}
	if err := checkOwnerControlPath(filepath.Dir(path), os.ModeDir|0o700); err != nil {
		return reply, err
	}
	if err := checkOwnerControlPath(path, os.ModeSocket|0o600); err != nil {
		return reply, err
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return reply, err
	}
	defer conn.Close()
	deadline := time.Now().Add(time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return reply, err
	}
	if _, err := conn.Write([]byte{action}); err != nil {
		return reply, err
	}
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&reply); err != nil {
		return reply, err
	}
	if reply.Error != "" {
		return reply, errors.New(reply.Error)
	}
	return reply, nil
}

func ownerReady(ctx context.Context, home, version string, wait bool) (ownerReply, error) {
	expectedBuild := buildID(version)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		// Check the worker before requesting a new one-time login link. Polling
		// for a version must not replace another invocation's sign-in link.
		reply, err := readOwnerControl(ctx, home, ownerStatus)
		if err == nil && wait && (reply.Version != version || reply.BuildID != expectedBuild) {
			err = fmt.Errorf("the running Godbot is version %s (%s), expected %s (%s)", reply.Version, reply.BuildID, version, expectedBuild)
		}
		if err == nil || !wait {
			return reply, err
		}
		select {
		case <-ctx.Done():
			return ownerReply{}, err
		case <-ticker.C:
		}
	}
}

func openMain(args []string, version string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("open", flag.ContinueOnError)
	flags.SetOutput(stderr)
	printURL := flags.Bool("print-url", false, "print a one-time owner sign-in link")
	noOpen := flags.Bool("no-open", false, "print the workbench address without issuing a sign-in link")
	wait := flags.Bool("wait", false, "wait for the managed Godbot worker to become ready")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || (*printURL && *noOpen) {
		fmt.Fprintln(stderr, "Usage: godbot open [--wait] [--print-url | --no-open]")
		return 2
	}
	home, err := hostHome()
	if err != nil {
		fmt.Fprintln(stderr, "godbot open:", err)
		return 1
	}
	ctx := context.Background()
	if *wait {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, workerStartLimit+time.Second)
		defer cancel()
	}
	reply, err := ownerReady(ctx, home, version, *wait)
	if err != nil {
		fmt.Fprintf(stderr, "godbot open: the managed workbench is unavailable (%v). Run godbot status and check the service logs.\n", err)
		return 1
	}
	if *printURL {
		login, err := readOwnerControl(ctx, home, ownerLogin)
		if err != nil {
			fmt.Fprintln(stderr, "godbot open: could not request a sign-in link.")
			return 1
		}
		fmt.Fprintln(stdout, login.LoginURL)
		return 0
	}
	if !*noOpen {
		handoff, err := readOwnerControl(ctx, home, ownerDesktop)
		if err == nil {
			err = openOwnerBrowser(handoff.BrowserPage)
		}
		if err != nil {
			fmt.Fprintln(stderr, "godbot open: could not open a browser. Run godbot open --print-url for a new sign-in link.")
			if !*wait {
				return 1
			}
		}
	}
	fmt.Fprintln(stdout, reply.Origin)
	return 0
}

func openOwnerBrowser(page string) error {
	command := "xdg-open"
	if runtime.GOOS == "darwin" {
		command = "open"
	} else if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return errors.New("no desktop session")
	}
	process := exec.Command(command, page)
	if err := process.Start(); err != nil {
		return err
	}
	finished := make(chan error, 1)
	go func() { finished <- process.Wait() }()
	select {
	case err := <-finished:
		return err
	case <-time.After(500 * time.Millisecond):
		return nil
	}
}
