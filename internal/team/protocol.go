// Package team serves the team channel shared by the desktop and mobile clients.
package team

import (
	"context"
	"encoding/json"
)

type Caller uint8

const (
	BrowserOwner Caller = iota + 1
	PhoneOwner
	RemotePeer
)

func (c Caller) IsOwner() bool {
	return c == BrowserOwner || c == PhoneOwner
}

type rpcCallerKey struct{}

// WithRPCCaller records the caller authenticated by the RPC transport.
func WithRPCCaller(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, rpcCallerKey{}, caller)
}

// RPCCaller is zero for calls outside an authenticated RPC transport.
func RPCCaller(ctx context.Context) Caller {
	caller, _ := ctx.Value(rpcCallerKey{}).(Caller)
	return caller
}

type Request struct {
	Endpoint string          `json:"endpoint"`
	Payload  json.RawMessage `json:"payload"`
}

type Reply struct {
	OK    bool   `json:"ok"`
	Value *any   `json:"value,omitempty"`
	Error *Fault `json:"error,omitempty"`
}

type Fault struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func Success(value any) Reply {
	return Reply{OK: true, Value: &value}
}

func Failure(code, message string) Reply {
	return Reply{Error: &Fault{Code: code, Message: message, Details: map[string]any{}}}
}

// FeedCursor lets a reconnecting client detect a host restart and replay missed notices.
type FeedCursor struct {
	Revision int64  `json:"revision"`
	API      int    `json:"api"`
	Boot     string `json:"boot"`
	Seq      int64  `json:"seq"`
}
