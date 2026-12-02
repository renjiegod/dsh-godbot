//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	macObservationGrantLimit   = 4096
	macObservationExchangeWait = 45 * time.Second
	macObservationNonceBytes   = 64 // hex-encoded 256-bit challenge
)

var (
	errMacObservationPeer  = errors.New("The local observation connection is not from the expected signed process")
	errMacObservationLink  = errors.New("The local window observation connection did not finish")
	errMacObservationClaim = errors.New("The local window observation ticket has already been used")
)

type macObservationPeer struct {
	pid              int
	identity, signer string
}

type macObservationPeerVerifier func(*net.UnixConn, macObservationPeer) error

type macObservationWireGrant struct {
	Request macBotObservationRequest `json:"request"`
	Expires time.Time                `json:"expires"`
}

type macObservationTicket struct {
	nonce   string
	grant   macObservationWireGrant
	claimed atomic.Bool
}

func newMacObservationTicket(req macBotObservationRequest, expires time.Time) (*macObservationTicket, error) {
	if !req.valid() || !validMacObservationExpiry(expires) {
		return nil, errMacBotObserveAuthority
	}
	var nonce [macObservationNonceBytes / 2]byte
	rand.Read(nonce[:])
	return &macObservationTicket{
		nonce: hex.EncodeToString(nonce[:]), grant: macObservationWireGrant{Request: req, Expires: expires.UTC()},
	}, nil
}

func validMacObservationExpiry(expires time.Time) bool {
	remaining := time.Until(expires)
	return remaining > 0 && remaining <= macObservationExchangeWait
}

// request is called on the host's accepted connection for this one launch.
// ctx belongs to the exact live host call. Closing the connection on
// revocation also withdraws the native owner's approval and capture.
func (ticket *macObservationTicket) request(parent context.Context, conn *net.UnixConn, appPID int,
	verify macObservationPeerVerifier) ([]byte, error) {
	if conn == nil {
		return nil, errMacObservationLink
	}
	defer conn.Close()
	ctx, cancel := context.WithDeadline(parent, ticket.grant.Expires)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(ticket.grant.Expires); err != nil {
		return nil, errors.Join(errMacObservationLink, ctx.Err())
	}
	if appPID <= 1 || verify == nil || verify(conn, macObservationPeer{appPID, desktopBundleIdentity, desktopBundleSigner}) != nil {
		return nil, errMacObservationPeer
	}
	var presented [macObservationNonceBytes]byte
	if _, err := io.ReadFull(conn, presented[:]); err != nil {
		return nil, errors.Join(errMacObservationLink, ctx.Err())
	}
	if subtle.ConstantTimeCompare(presented[:], []byte(ticket.nonce)) != 1 {
		return nil, errMacObservationPeer
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ticket.claimed.CompareAndSwap(false, true) {
		return nil, errMacObservationClaim
	}
	if err := writeMacObservationGrant(conn, ticket.grant); err != nil {
		return nil, errors.Join(errMacObservationLink, ctx.Err())
	}
	// The grant fixes the exact pixel count. No arbitrary length or filename
	// can come back from the graphical process.
	req := ticket.grant.Request
	bgra := make([]byte, req.Width*req.Height*macFrameBytesPerPixel)
	if _, err := io.ReadFull(conn, bgra); err != nil {
		return nil, errors.Join(errMacObservationLink, ctx.Err())
	}
	var trailing [1]byte
	if n, err := conn.Read(trailing[:]); n != 0 || err != io.EOF {
		return nil, errors.Join(errMacObservationLink, ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return bgra, nil
}

type macObservationCapture func(context.Context, macBotObservationRequest, func() macBotObservationGrant) (macWindowFrame, error)

// The application connects after its explicit launch. It invokes the window
// picker only when the user takes the local action in capture.
func serveMacObservation(parent context.Context, conn *net.UnixConn, nonce string, hostPID int,
	verify macObservationPeerVerifier, capture macObservationCapture) error {
	if conn == nil {
		return errMacObservationLink
	}
	defer conn.Close()
	if len(nonce) != macObservationNonceBytes || hostPID <= 1 || verify == nil || capture == nil ||
		verify(conn, macObservationPeer{hostPID, desktopCLIIdentity, desktopCLISigner}) != nil {
		return errMacObservationPeer
	}
	if err := parent.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(parent, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(time.Now().Add(macObservationExchangeWait)); err != nil {
		return errMacObservationLink
	}
	if _, err := io.WriteString(conn, nonce); err != nil {
		return errors.Join(errMacObservationLink, parent.Err())
	}
	grant, err := readMacObservationGrant(conn)
	if err != nil {
		return errors.Join(errMacObservationLink, parent.Err())
	}
	ctx, cancel := context.WithDeadlineCause(parent, grant.Expires, errMacCaptureExpired)
	defer cancel()
	if err := conn.SetDeadline(grant.Expires); err != nil {
		return errMacObservationLink
	}
	// The host has no more commands on this channel. Extra data, disconnect
	// or timeout revokes the grant even while the user's picker is open.
	ctx, disconnect := context.WithCancelCause(ctx)
	defer disconnect(nil)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		var incoming [1]byte
		_, _ = conn.Read(incoming[:])
		disconnect(errMacObservationLink)
	}()
	defer func() {
		_ = conn.Close()
		<-drained
	}()
	frame, err := capture(ctx, grant.Request, func() macBotObservationGrant {
		if ctx.Err() != nil {
			return macBotObservationGrant{}
		}
		return macBotObservationGrant{request: grant.Request, expires: grant.Expires}
	})
	if err != nil {
		return err
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	req := grant.Request
	if frame.window.width != req.Width || frame.window.height != req.Height ||
		len(frame.bgra) != req.Width*req.Height*macFrameBytesPerPixel {
		return errMacFrameData
	}
	if _, err := conn.Write(frame.bgra); err != nil {
		return errors.Join(errMacObservationLink, context.Cause(ctx))
	}
	return context.Cause(ctx)
}

// The real local action supplies its retained window and runs this on a worker.
func (owner *macGraphicalOwner) serveBotObservation(ctx context.Context, conn *net.UnixConn, nonce string,
	hostPID int, retainedWindow unsafe.Pointer) error {
	return serveMacObservation(ctx, conn, nonce, hostPID, verifyMacObservationPeer,
		func(ctx context.Context, req macBotObservationRequest, authorize func() macBotObservationGrant) (macWindowFrame, error) {
			return owner.observeBotFromCocoa(ctx, req, authorize, retainedWindow)
		})
}

func writeMacObservationGrant(w io.Writer, grant macObservationWireGrant) error {
	raw, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	buf := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(buf, uint32(len(raw)))
	copy(buf[4:], raw)
	_, err = w.Write(buf)
	return err
}

func readMacObservationGrant(r io.Reader) (macObservationWireGrant, error) {
	var grant macObservationWireGrant
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return grant, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > macObservationGrantLimit {
		return grant, errMacObservationLink
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return grant, err
	}
	if err := json.Unmarshal(payload, &grant); err != nil || !grant.Request.valid() ||
		!validMacObservationExpiry(grant.Expires) {
		return grant, errMacBotObserveAuthority
	}
	return grant, nil
}
