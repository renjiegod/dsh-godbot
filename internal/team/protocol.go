// Package team serves the team channel shared by the desktop and mobile clients.
package team

import (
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
