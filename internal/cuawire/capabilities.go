// Package cuawire probes the published DSH macOS helper's protocol-1 socket.
package cuawire

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net"
	"time"

	"github.com/google/uuid"
)

const (
	handshakeBytes = 8192
	operationBytes = 1024
	probeTimeout   = 3 * time.Second
)

var (
	ErrAuthorization = errors.New("CUA capabilities probe is not authorized")
	ErrPeer          = errors.New("CUA helper identity could not be verified")
	ErrProtocol      = errors.New("CUA helper sent an invalid protocol frame")
	ErrTransport     = errors.New("CUA helper connection failed")
	ErrRefused       = errors.New("CUA helper refused the capabilities probe")
)

// Identity pins a known helper executable, process and instance. These values
// must come from trusted verification, never from this connection's reply.
type Identity struct {
	ExecutableSHA256 [sha256.Size]byte
	PID              int
	InstanceID       string
}

// ProbeOptions supplies authorization and peer verification from the caller.
// VerifyPeer must attest the OS socket peer against the pinned process and
// signed executable. A matching runtime key on the wire is only a consistency
// check. Authorize must check that the caller still owns this specific probe.
type ProbeOptions struct {
	Enabled    bool
	Expected   Identity
	VerifyPeer func(context.Context, net.Conn, Identity) error
	Authorize  func(context.Context) bool
}

// Capabilities reports the helper's non-prompting permission preflight. A nil
// SessionLocked means the helper could not observe the console lock state.
type Capabilities struct {
	Accessibility   bool
	ScreenRecording bool
	SessionLocked   *bool
}

type helloConfig struct {
	MaxRequestBytes     int `json:"maxRequestBytes"`
	MaxResponseBytes    int `json:"maxResponseBytes"`
	AXTimeoutMs         int `json:"axTimeoutMs"`
	TextEventIntervalMs int `json:"textEventIntervalMs"`
	MaxClickHoldMs      int `json:"maxClickHoldMs"`
	ScreenshotTimeoutMs int `json:"screenshotTimeoutMs"`
	TimeoutMs           int `json:"timeoutMs"`
	GraceMs             int `json:"graceMs"`
}

// ProbeCapabilities admits one fresh, dedicated connection and sends exactly
// one getCapabilities request. It owns and closes conn on every path. The
// caller obtains the connection and the pinned identity separately.
func ProbeCapabilities(parent context.Context, conn net.Conn, opts ProbeOptions) (status Capabilities, err error) {
	if conn == nil {
		return Capabilities{}, ErrTransport
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	defer func() {
		if ctx.Err() != nil {
			status, err = Capabilities{}, ctx.Err()
		}
	}()
	if !opts.Enabled || opts.Authorize == nil || !authorized(ctx, opts.Authorize) {
		return Capabilities{}, ErrAuthorization
	}
	target := opts.Expected
	if target.PID <= 1 || target.PID > math.MaxInt32 || !validInstanceID(target.InstanceID) ||
		target.ExecutableSHA256 == ([sha256.Size]byte{}) || opts.VerifyPeer == nil {
		return Capabilities{}, ErrPeer
	}
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return Capabilities{}, ErrTransport
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if opts.VerifyPeer(ctx, conn, target) != nil {
		return Capabilities{}, ErrPeer
	}
	if !authorized(ctx, opts.Authorize) {
		return Capabilities{}, ErrAuthorization
	}
	runtimeKey := hex.EncodeToString(target.ExecutableSHA256[:])
	hello := struct {
		Type       string      `json:"type"`
		Protocol   int         `json:"protocol"`
		RuntimeKey string      `json:"runtimeKey"`
		Config     helloConfig `json:"config"`
	}{"hello", 1, runtimeKey, helloConfig{
		MaxRequestBytes: operationBytes, MaxResponseBytes: operationBytes,
		AXTimeoutMs: 1000, TextEventIntervalMs: 0, MaxClickHoldMs: 0,
		ScreenshotTimeoutMs: 1000, TimeoutMs: 1000, GraceMs: 1000,
	}}
	reader := bufio.NewReaderSize(conn, handshakeBytes)
	if err := writeFrame(conn, hello, handshakeBytes); err != nil {
		return Capabilities{}, err
	}
	ready, err := readFrame(reader, handshakeBytes)
	if err != nil {
		return Capabilities{}, err
	}
	if err := validateReady(ready, runtimeKey, target); err != nil {
		return Capabilities{}, err
	}
	if !authorized(ctx, opts.Authorize) {
		return Capabilities{}, ErrAuthorization
	}
	id := rand.Text()
	request := struct {
		ID     string   `json:"id"`
		Method string   `json:"method"`
		Params struct{} `json:"params"`
	}{id, "getCapabilities", struct{}{}}
	if err := writeFrame(conn, request, operationBytes); err != nil {
		return Capabilities{}, err
	}
	reply, err := readFrame(reader, operationBytes)
	if err != nil {
		return Capabilities{}, err
	}
	if !authorized(ctx, opts.Authorize) {
		return Capabilities{}, ErrAuthorization
	}
	return decodeCapabilities(reply, id)
}

func authorized(ctx context.Context, check func(context.Context) bool) bool {
	return ctx.Err() == nil && check(ctx) && ctx.Err() == nil
}

func validInstanceID(id string) bool {
	return len(id) == 36 && uuid.Validate(id) == nil
}

func validateReady(frame wireObject, key string, target Identity) error {
	kind, ok := wireString(frame["type"])
	if kind == "error" && frame.has("type", "code", "message") && validRefusal(frame) {
		return ErrRefused
	}
	if !ok || kind != "ready" || !frame.has("type", "protocol", "runtimeKey", "pid", "instanceId") {
		return ErrProtocol
	}
	var version, pid int
	if json.Unmarshal(frame["protocol"], &version) != nil || version != 1 ||
		json.Unmarshal(frame["pid"], &pid) != nil || pid <= 1 {
		return ErrProtocol
	}
	runtimeKey, keyOK := wireString(frame["runtimeKey"])
	instance, instanceOK := wireString(frame["instanceId"])
	if !keyOK || !instanceOK || !validInstanceID(instance) {
		return ErrProtocol
	}
	if runtimeKey != key || pid != target.PID || instance != target.InstanceID {
		return ErrPeer
	}
	return nil
}

func decodeCapabilities(frame wireObject, id string) (Capabilities, error) {
	if got, ok := wireString(frame["id"]); !ok || got != id {
		return Capabilities{}, ErrProtocol
	}
	if frame.has("id", "error") {
		failure, err := decodeObject(frame["error"])
		if err == nil && failure.has("code", "message") && validRefusal(failure) {
			return Capabilities{}, ErrRefused
		}
		return Capabilities{}, ErrProtocol
	}
	if !frame.has("id", "result") {
		return Capabilities{}, ErrProtocol
	}
	result, err := decodeObject(frame["result"])
	if err != nil || !result.has("permissions", "sessionLocked") {
		return Capabilities{}, ErrProtocol
	}
	permissions, err := decodeObject(result["permissions"])
	if err != nil || !permissions.has("accessibility", "screenRecording") {
		return Capabilities{}, ErrProtocol
	}
	var accessibility, screenRecording, locked *bool
	if json.Unmarshal(permissions["accessibility"], &accessibility) != nil || accessibility == nil ||
		json.Unmarshal(permissions["screenRecording"], &screenRecording) != nil || screenRecording == nil ||
		json.Unmarshal(result["sessionLocked"], &locked) != nil {
		return Capabilities{}, ErrProtocol
	}
	return Capabilities{Accessibility: *accessibility, ScreenRecording: *screenRecording, SessionLocked: locked}, nil
}
