package linkproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Errors of the envelope checks.
var (
	ErrInvalidControlFrame = errors.New("linkproto: invalid control frame")
	ErrInvalidMessage      = errors.New("linkproto: invalid tunnel message")
	ErrRelayFrameTooLarge  = errors.New("linkproto: control frame exceeds the relay frame limit")
	ErrInvalidLimit        = errors.New("linkproto: invalid frame size limit")
	errControlTooLarge     = errors.New("linkproto: control frame exceeds its limit")
	errRelayTooLarge       = errors.New("linkproto: relay frame exceeds its limit")
)

// Limit is one of the two frame size limits hello.ack sets. The zero Limit is unset
// (the protocol maximum applies).
type Limit struct {
	set   bool
	value float64
}

// LimitOf reads a limit from a hello.ack field: absent means unset, a JSON number is
// that number, anything else makes every frame of that kind fail (as Math.min with a
// non-number does).
func LimitOf(raw json.RawMessage, present bool) Limit {
	if !present {
		return Limit{}
	}
	if v, ok := NumberValue(raw); ok {
		return Limit{set: true, value: v}
	}
	return Limit{set: true, value: math.NaN()}
}

// Limits are the frame size limits of one relay connection.
type Limits struct {
	Control Limit
	Relay   Limit
}

func (l Limits) check(bytes int, typ string) error {
	configured, protocolMaximum := l.Control, float64(MaxControlFrameBytes)
	if typ == "relay" {
		configured, protocolMaximum = l.Relay, float64(MaxRelayFrameBytes)
	}
	maximum := protocolMaximum
	if configured.set {
		maximum = math.Min(protocolMaximum, configured.value)
	}
	if !IsSafeInteger(maximum) || maximum <= 0 {
		return ErrInvalidLimit
	}
	if float64(bytes) > maximum {
		if typ == "relay" {
			return errRelayTooLarge
		}
		return errControlTooLarge
	}
	return nil
}

// Payload is a decoded frame or message payload: the fields of a JSON object. An array
// payload passes the envelope check (typeof [] is 'object') and has no fields.
type Payload map[string]json.RawMessage

// Has reports whether the field is present.
func (p Payload) Has(name string) bool { _, ok := p[name]; return ok }

// Str returns the field when it is a JSON string.
func (p Payload) Str(name string) (string, bool) { return StringValue(p[name]) }

// Num returns the field when it is a JSON number.
func (p Payload) Num(name string) (float64, bool) { return NumberValue(p[name]) }

// Bool returns the field when it is true or false.
func (p Payload) Bool(name string) (value, ok bool) {
	switch string(bytes.TrimSpace(p[name])) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// Strings returns the field when it is an array of strings.
func (p Payload) Strings(name string) ([]string, bool) {
	raw := bytes.TrimSpace(p[name])
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := StringValue(item)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// Frame is a decoded control frame.
type Frame struct {
	ID         string
	Type       string
	Payload    Payload
	RawPayload json.RawMessage
}

// Message is a decoded tunnel message.
type Message struct {
	ID         string
	Type       string
	Payload    Payload
	RawPayload json.RawMessage
}

type envelope struct {
	V         int    `json:"v"`
	ID        string `json:"id"`
	Type      string `json:"type"`
	Timestamp int64  `json:"timestamp"`
	Payload   any    `json:"payload"`
}

// NewID is a fresh frame or message id (crypto.randomUUID).
func NewID() string { return uuid.NewString() }

// EncodeControlFrame builds a control frame with a fresh id and the current time, as
// createControlFrame and encodeControlFrame do, and returns it with its id.
func EncodeControlFrame(typ string, payload any, limits Limits) ([]byte, string, error) {
	id := NewID()
	data, err := MarshalJS(envelope{V: ProtocolVersion, ID: id, Type: typ, Timestamp: time.Now().UnixMilli(), Payload: payload})
	if err != nil {
		return nil, "", err
	}
	if _, err := parseEnvelope(data, IsControlFrameType, ErrInvalidControlFrame); err != nil {
		return nil, "", err
	}
	if err := limits.check(len(data), typ); err != nil {
		return nil, "", err
	}
	return data, id, nil
}

// DecodeControlFrame checks a frame from the relay the way decodeControlFrame does.
func DecodeControlFrame(data []byte, limits Limits) (*Frame, error) {
	if len(data) > MaxRelayFrameBytes {
		return nil, ErrRelayFrameTooLarge
	}
	if !utf8.Valid(data) {
		return nil, ErrInvalidControlFrame
	}
	env, err := parseEnvelope(data, IsControlFrameType, ErrInvalidControlFrame)
	if err != nil {
		return nil, err
	}
	if err := limits.check(len(data), env.typ); err != nil {
		return nil, err
	}
	return &Frame{ID: env.id, Type: env.typ, Payload: env.payload, RawPayload: env.raw}, nil
}

// EncodeMessage builds a tunnel message with a fresh id (createMessage, encodeMessage).
func EncodeMessage(typ string, payload any) ([]byte, string, error) {
	id := NewID()
	data, err := MarshalJS(envelope{V: ProtocolVersion, ID: id, Type: typ, Timestamp: time.Now().UnixMilli(), Payload: payload})
	return data, id, err
}

// DecodeMessage checks a decrypted tunnel message the way decodeMessage does.
func DecodeMessage(data []byte) (*Message, error) {
	env, err := parseEnvelope(data, IsMessageType, ErrInvalidMessage)
	if err != nil {
		return nil, err
	}
	return &Message{ID: env.id, Type: env.typ, Payload: env.payload, RawPayload: env.raw}, nil
}

type parsed struct {
	id, typ string
	payload Payload
	raw     json.RawMessage
}

// parseEnvelope mirrors isEnvelope: v === 1, a non-empty string id, a known type, a
// numeric timestamp and an object (or array) payload; extra fields are allowed.
func parseEnvelope(data []byte, known func(string) bool, invalid error) (parsed, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return parsed{}, invalid
	}
	if v, ok := NumberValue(top["v"]); !ok || v != ProtocolVersion {
		return parsed{}, invalid
	}
	id, ok := StringValue(top["id"])
	if !ok || id == "" {
		return parsed{}, invalid
	}
	typ, ok := StringValue(top["type"])
	if !ok || !known(typ) {
		return parsed{}, invalid
	}
	if _, ok := NumberValue(top["timestamp"]); !ok {
		return parsed{}, invalid
	}
	raw := bytes.TrimSpace(top["payload"])
	payload := Payload{}
	switch firstByte(raw) {
	case '{':
		if err := json.Unmarshal(raw, &payload); err != nil {
			return parsed{}, invalid
		}
	case '[':
	default:
		return parsed{}, invalid
	}
	return parsed{id: id, typ: typ, payload: payload, raw: raw}, nil
}

// MarshalJS encodes like JSON.stringify: no HTML escaping and no trailing newline.
func MarshalJS(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// StringValue decodes a JSON string.
func StringValue(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if firstByte(raw) != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// NumberValue decodes a JSON number. Numbers too large for a float64 become ±Inf, as in
// JavaScript.
func NumberValue(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	b := firstByte(raw)
	if b != '-' && (b < '0' || b > '9') {
		return 0, false
	}
	if !json.Valid(raw) {
		return 0, false
	}
	v, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		var numErr *strconv.NumError
		if errors.As(err, &numErr) && errors.Is(numErr.Err, strconv.ErrRange) {
			return v, true
		}
		return 0, false
	}
	return v, true
}

// IsSafeInteger mirrors Number.isSafeInteger.
func IsSafeInteger(v float64) bool {
	return !math.IsInf(v, 0) && !math.IsNaN(v) && math.Trunc(v) == v && math.Abs(v) <= 9007199254740991
}

func firstByte(raw []byte) byte {
	if len(raw) == 0 {
		return 0
	}
	return raw[0]
}
