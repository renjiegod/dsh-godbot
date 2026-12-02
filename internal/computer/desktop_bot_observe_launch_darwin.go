//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	macObservationSocketPrefix = "godbot-observe-"
	macObservationSocketName   = "observe.sock"
	macObservationSocketEnv    = "GODBOT_MAC_OBSERVE_SOCKET"
	macObservationNonceEnv     = "GODBOT_MAC_OBSERVE_NONCE"
	macObservationPIDEnv       = "GODBOT_MAC_OBSERVE_HOST_PID"
	macObservationWidth        = 960
	macObservationHeight       = 640
	macObservationPNGMax       = 4 << 20
)

type macObservationLaunch struct {
	socket, nonce string
	hostPID       int
}

func readMacObservationLaunch(lookup func(string) (string, bool)) (macObservationLaunch, bool, error) {
	path, hasSocket := lookup(macObservationSocketEnv)
	nonce, hasNonce := lookup(macObservationNonceEnv)
	rawPID, hasPID := lookup(macObservationPIDEnv)
	if !hasSocket && !hasNonce && !hasPID {
		return macObservationLaunch{}, false, nil
	}
	pid, err := strconv.ParseInt(rawPID, 10, 32)
	parent := filepath.Dir(path)
	_, nonceErr := hex.DecodeString(nonce)
	if err != nil || pid < 2 || nonceErr != nil || len(nonce) != macObservationNonceBytes ||
		filepath.Dir(parent) != "/tmp" || !strings.HasPrefix(filepath.Base(parent), macObservationSocketPrefix) ||
		filepath.Join(parent, macObservationSocketName) != path || len(path) >= 96 {
		return macObservationLaunch{}, true, errMacObservationLink
	}
	return macObservationLaunch{path, nonce, int(pid)}, true, nil
}

func (launch macObservationLaunch) connect(ctx context.Context) (*net.UnixConn, error) {
	if err := validatePrivateDir(filepath.Dir(launch.socket)); err != nil {
		return nil, errMacObservationLink
	}
	info, err := os.Lstat(launch.socket)
	if err != nil || !ownedSocket(info) || info.Mode().Perm() != 0600 {
		return nil, errMacObservationLink
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", launch.socket)
	if err != nil {
		return nil, errors.Join(errMacObservationLink, ctx.Err())
	}
	return conn.(*net.UnixConn), nil
}

func (s *WebService) checkBotWindowObservation(ctx context.Context) error {
	access := s.permissions
	release, err := access.beginWindowObservation()
	if err != nil {
		return err
	}
	defer release()
	_, _, err = access.verifyObservationApplication(ctx)
	return err
}

func (s *WebService) observeBotWindow(ctx context.Context, request BotWindowObservationRequest) (BotWindowObservationResult, error) {
	req := macBotObservationRequest{Bot: request.BotID, Session: request.SessionID, Turn: request.Turn,
		Step: request.Step, Call: request.CallID, Width: macObservationWidth, Height: macObservationHeight}
	if !req.valid() {
		return BotWindowObservationResult{}, errMacBotObserveAuthority
	}
	if err := ctx.Err(); err != nil {
		return BotWindowObservationResult{}, err
	}
	access := s.permissions
	release, err := access.beginWindowObservation()
	if err != nil {
		return BotWindowObservationResult{}, err
	}
	defer release()
	path, seal, err := access.verifyObservationApplication(ctx)
	if err != nil {
		return BotWindowObservationResult{}, err
	}
	return requestMacBotWindow(ctx, req, func(launch macObservationLaunch) (int, error) {
		return launchMacObservationApp(path, launch)
	}, func(conn *net.UnixConn, peer macObservationPeer) error {
		peer.seal = seal
		return verifyMacObservationPeer(conn, peer)
	})
}

func (a *desktopPermissionAccess) beginWindowObservation() (func(), error) {
	if !a.prompt.TryLock() {
		return nil, ErrBotWindowObservationBusy
	}
	release, err := a.holdCompanion()
	if err != nil {
		a.prompt.Unlock()
		if errors.Is(err, ErrBotWindowObservationBusy) {
			return nil, ErrBotWindowObservationBusy
		}
		return nil, ErrBotWindowObservationUnavailable
	}
	return func() {
		release()
		a.prompt.Unlock()
	}, nil
}

func (a *desktopPermissionAccess) verifyObservationApplication(ctx context.Context) (string, macObservationSeal, error) {
	if err := ctx.Err(); err != nil {
		return "", macObservationSeal{}, err
	}
	app, err := a.installed()
	if err != nil {
		return "", macObservationSeal{}, ErrBotWindowObservationUnavailable
	}
	seal, err := app.observationSeal(ctx, a.verify)
	if err != nil {
		return "", macObservationSeal{}, errors.Join(ErrBotWindowObservationUnavailable, ctx.Err())
	}
	// Read the definition again after verifying the code signature. A pending
	// disable or changed bundle must prevent native launch.
	if current, err := a.application(); err != nil || current != app.path {
		return "", macObservationSeal{}, ErrBotWindowObservationUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", macObservationSeal{}, err
	}
	return app.path, seal, nil
}

// Derive the expected process seal from the exact archive bytes checked by the
// managed installation reader. Running another validly signed build swapped in
// at the installed path will not match this seal.
func (app desktopApplicationSnapshot) observationSeal(ctx context.Context, verify func(context.Context, string) error) (macObservationSeal, error) {
	scratch, err := os.MkdirTemp("", "godbot-observation-seal-")
	if err != nil {
		return macObservationSeal{}, err
	}
	defer os.RemoveAll(scratch)
	bundle := filepath.Join(scratch, desktopAppName)
	for name, data := range app.files {
		if err := ctx.Err(); err != nil {
			return macObservationSeal{}, err
		}
		path := filepath.Join(bundle, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return macObservationSeal{}, err
		}
		mode := os.FileMode(0600)
		if name == preparedDesktopBinary {
			mode = 0700
		}
		if err := os.WriteFile(path, data, mode); err != nil {
			return macObservationSeal{}, err
		}
	}
	if err := verify(ctx, bundle); err != nil {
		return macObservationSeal{}, err
	}
	return macObservationBundleSeal(bundle)
}

func requestMacBotWindow(parent context.Context, req macBotObservationRequest,
	launch func(macObservationLaunch) (int, error), verify macObservationPeerVerifier) (BotWindowObservationResult, error) {
	ctx, cancel := context.WithTimeout(parent, macObservationExchangeWait)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return BotWindowObservationResult{}, err
	}
	deadline, _ := ctx.Deadline()
	ticket, err := newMacObservationTicket(req, deadline)
	if err != nil {
		return BotWindowObservationResult{}, err
	}
	dir, err := os.MkdirTemp("/tmp", macObservationSocketPrefix)
	if err != nil {
		return BotWindowObservationResult{}, errMacObservationLink
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, macObservationSocketName)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return BotWindowObservationResult{}, errMacObservationLink
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return BotWindowObservationResult{}, errMacObservationLink
	}
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	if err := ctx.Err(); err != nil {
		return BotWindowObservationResult{}, err
	}
	pid, err := launch(macObservationLaunch{socket: socket, nonce: ticket.nonce, hostPID: os.Getpid()})
	if err != nil {
		return BotWindowObservationResult{}, errors.Join(err, ctx.Err())
	}
	_ = listener.SetDeadline(deadline)
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return BotWindowObservationResult{}, errors.Join(errMacObservationLink, ctx.Err())
		}
		bgra, err := ticket.request(ctx, conn, pid, verify)
		// A wrong process or challenge must not consume the real app's ticket.
		if errors.Is(err, errMacObservationPeer) && !ticket.claimed.Load() && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return BotWindowObservationResult{}, err
		}
		return encodeMacObservation(ctx, req.Width, req.Height, bgra)
	}
}

func encodeMacObservation(ctx context.Context, width, height int, bgra []byte) (BotWindowObservationResult, error) {
	if width < 1 || width > macObservationWidth || height < 1 || height > macObservationHeight ||
		len(bgra) != width*height*macFrameBytesPerPixel {
		return BotWindowObservationResult{}, errMacFrameData
	}
	if err := ctx.Err(); err != nil {
		return BotWindowObservationResult{}, err
	}
	// The native capture has already copied tightly packed BGRA into a buffer
	// owned by this call. Convert it in place without making a second image.
	for i := 0; i < len(bgra); i += macFrameBytesPerPixel {
		bgra[i], bgra[i+2] = bgra[i+2], bgra[i]
	}
	frame := &image.RGBA{Pix: bgra, Stride: width * macFrameBytesPerPixel, Rect: image.Rect(0, 0, width, height)}
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&out, frame); err != nil {
		return BotWindowObservationResult{}, errMacFrameData
	}
	if err := ctx.Err(); err != nil {
		return BotWindowObservationResult{}, err
	}
	if out.Len() > macObservationPNGMax {
		return BotWindowObservationResult{}, errMacFrameData
	}
	return BotWindowObservationResult{PNG: out.Bytes(), Width: width, Height: height}, nil
}
