package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// The v4 event line (dsh-session-format-v1-to-v2 codec.ts, used unchanged by v4):
//
//	{"type","seq","time","data"[,"ignorable":true][,"sourceEventSeqs"][,"surfaceOp"]}
//
// in that key order, with sourceEventSeqs written as dsh's seq ranges: a strictly
// increasing list folds runs of three or more into [start, end] pairs. Lines are
// written the way JavaScript's JSON.stringify writes them, so an event Go appends
// and the same event dsh appended are the same bytes apart from seq and time.

var eventKeys = map[string]bool{"type": true, "seq": true, "time": true, "data": true, "ignorable": true, "sourceEventSeqs": true, "surfaceOp": true}

// maxSafeInteger is JavaScript's Number.MAX_SAFE_INTEGER.
const maxSafeInteger = 1<<53 - 1

// count reads a non-negative safe integer (dsh sessionFormatCount, isEventSeq).
func count(raw json.RawMessage) (int64, bool) {
	value, ok := safeInteger(raw)
	return value, ok && value >= 0
}

func safeInteger(raw json.RawMessage) (int64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == '"' || raw[0] == '[' || raw[0] == '{' || bytes.Equal(raw, []byte("-0")) {
		return 0, false
	}
	number, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || number != math.Trunc(number) || math.Abs(number) > maxSafeInteger {
		return 0, false
	}
	return int64(number), true
}

// decodeLine reads one committed event line as dsh's v4 decoder does: the required
// keys, no others, ignorable only as true, and sourceEventSeqs as unique earlier
// seqs (plain or as ranges). The surface marker is checked here only for its
// shape; whether it may appear is the surface rules' business (surface.go). An
// unknown ignorable event keeps whatever marker it carries, unread.
func decodeLine(line []byte) (Event, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil || fields == nil {
		return Event{}, fmt.Errorf("%w: event line is not a JSON object", ErrUninterpretable)
	}
	for _, key := range []string{"type", "seq", "time", "data"} {
		if _, ok := fields[key]; !ok {
			return Event{}, fmt.Errorf("%w: event line lacks %s", ErrUninterpretable, key)
		}
	}
	for key := range fields {
		if !eventKeys[key] {
			return Event{}, fmt.Errorf("%w: event line has unexpected field %s", ErrUninterpretable, key)
		}
	}
	event := Event{Data: fields["data"], Raw: append(json.RawMessage(nil), line...)}
	if json.Unmarshal(fields["type"], &event.Type) != nil {
		return Event{}, fmt.Errorf("%w: event type must be a string", ErrUninterpretable)
	}
	var ok bool
	if event.Seq, ok = count(fields["seq"]); !ok {
		return Event{}, fmt.Errorf("%w: %s: seq must be a non-negative safe integer", ErrUninterpretable, event.Type)
	}
	if event.Time, ok = safeInteger(fields["time"]); !ok {
		return Event{}, fmt.Errorf("%w: %s at seq %d: time must be a safe integer", ErrUninterpretable, event.Type, event.Seq)
	}
	if raw, present := fields["ignorable"]; present {
		if string(bytes.TrimSpace(raw)) != "true" {
			return Event{}, fmt.Errorf("%w: %s at seq %d: ignorable must be true when present", ErrUninterpretable, event.Type, event.Seq)
		}
		event.Ignorable = true
	}
	if raw, present := fields["sourceEventSeqs"]; present {
		seqs, err := decodeSeqRanges(raw, event.Seq)
		if err != nil {
			return Event{}, fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, event.Type, event.Seq, err)
		}
		event.SourceEventSeqs = seqs
	}
	if raw, present := fields["surfaceOp"]; present {
		var op SurfaceOp
		if err := op.UnmarshalJSON(raw); err == nil {
			event.SurfaceOp = &op
		} else if KnownTypes[event.Type] || !event.Ignorable {
			return Event{}, fmt.Errorf("%w: %s at seq %d: %v", ErrInvalid, event.Type, event.Seq, err)
		}
	}
	return event, nil
}

// decodeSeqRanges is dsh's decodeSeqRanges: members and [start, end] ranges, every
// seq below the event's own, no duplicates, strictly increasing when a range is used.
func decodeSeqRanges(raw json.RawMessage, seq int64) ([]int64, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("sourceEventSeqs must be an array")
	}
	out := []int64{}
	ranged := false
	for _, entry := range entries {
		var pair []json.RawMessage
		if json.Unmarshal(entry, &pair) != nil || pair == nil {
			value, ok := count(entry)
			if !ok {
				return nil, fmt.Errorf("sourceEventSeqs member must be a non-negative safe integer")
			}
			out = append(out, value)
			continue
		}
		if len(pair) != 2 {
			return nil, fmt.Errorf("sourceEventSeqs range must be a [start, end] pair")
		}
		start, okStart := count(pair[0])
		end, okEnd := count(pair[1])
		if !okStart || !okEnd || start > end || end >= seq || end-start+1 > seq-int64(len(out)) {
			return nil, fmt.Errorf("sourceEventSeqs range exceeds its event seq")
		}
		for current := start; current <= end; current++ {
			out = append(out, current)
		}
		ranged = true
	}
	seen := map[int64]bool{}
	for i, source := range out {
		if source >= seq || seen[source] {
			return nil, fmt.Errorf("sourceEventSeqs ranges must contain unique earlier seqs")
		}
		seen[source] = true
		if ranged && i > 0 && source <= out[i-1] {
			return nil, fmt.Errorf("sourceEventSeqs ranges must be strictly increasing")
		}
	}
	return out, nil
}

// encodeSeqRanges is dsh's encodeSeqRanges.
func encodeSeqRanges(values []int64) []any {
	out := make([]any, 0, len(values))
	for i := 1; i < len(values); i++ {
		if values[i] <= values[i-1] {
			for _, value := range values {
				out = append(out, value)
			}
			return out
		}
	}
	for i := 0; i < len(values); {
		start := values[i]
		end := start
		for i+1 < len(values) && values[i+1] == end+1 {
			i++
			end++
		}
		switch end - start {
		case 0:
			out = append(out, start)
		case 1:
			out = append(out, start, end)
		default:
			out = append(out, [2]int64{start, end})
		}
		i++
	}
	return out
}

// encodeLine writes an event as a v4 line.
func encodeLine(e Event) ([]byte, error) {
	data, err := jsJSON(e.Data)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`{"type":`)
	typ, err := jsJSON(e.Type)
	if err != nil {
		return nil, err
	}
	buf.Write(typ)
	fmt.Fprintf(&buf, `,"seq":%d,"time":%d,"data":`, e.Seq, e.Time)
	buf.Write(data)
	if e.Ignorable {
		buf.WriteString(`,"ignorable":true`)
	}
	if e.SourceEventSeqs != nil {
		ranges, err := jsJSON(encodeSeqRanges(e.SourceEventSeqs))
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"sourceEventSeqs":`)
		buf.Write(ranges)
	}
	if e.SurfaceOp != nil {
		op, _ := e.SurfaceOp.MarshalJSON()
		buf.WriteString(`,"surfaceOp":`)
		buf.Write(op)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// jsJSON encodes a value the way JSON.stringify does for the JSON value domain:
// no HTML escaping, and U+2028 and U+2029 written as themselves. A json.RawMessage
// (or []byte holding JSON) is validated and compacted. Object keys keep their
// order for structs and raw JSON; Go maps are written sorted.
func jsJSON(value any) ([]byte, error) {
	var raw []byte
	isRaw := false
	switch v := value.(type) {
	case json.RawMessage:
		raw, isRaw = v, true
	case []byte:
		raw, isRaw = v, true
	}
	if value == nil || (isRaw && raw == nil) {
		return nil, fmt.Errorf("%w: event data is missing", ErrInvalid)
	}
	var buf bytes.Buffer
	if isRaw {
		if !json.Valid(raw) {
			return nil, fmt.Errorf("%w: event data is not valid JSON", ErrInvalid)
		}
		if err := json.Compact(&buf, raw); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	} else {
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(value); err != nil {
			return nil, fmt.Errorf("%w: event data: %v", ErrInvalid, err)
		}
		buf.Truncate(buf.Len() - 1) // the encoder's newline
	}
	return unescapeSeparators(buf.Bytes()), nil
}

// unescapeSeparators turns the   and   escapes Go always writes back
// into the characters, as JSON.stringify leaves them. Only escapes inside strings
// can occur, and an escaped backslash before "u2028" is left alone.
func unescapeSeparators(src []byte) []byte {
	if !bytes.Contains(src, []byte(`\u202`)) {
		return src
	}
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); i++ {
		if src[i] != '\\' || i+1 >= len(src) {
			out = append(out, src[i])
			continue
		}
		if src[i+1] == 'u' && i+5 < len(src) && string(src[i+2:i+5]) == "202" && (src[i+5] == '8' || src[i+5] == '9') {
			if src[i+5] == '8' {
				out = append(out, " "...)
			} else {
				out = append(out, " "...)
			}
			i += 5
			continue
		}
		out = append(out, src[i], src[i+1]) // any other escape, kept whole
		i++
	}
	return out
}
