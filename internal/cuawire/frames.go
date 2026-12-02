package cuawire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

type wireObject map[string]json.RawMessage

func (obj wireObject) has(keys ...string) bool {
	if len(obj) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, exists := obj[key]; !exists {
			return false
		}
	}
	return true
}

func writeFrame(out io.Writer, frame any, max int) error {
	data, err := json.Marshal(frame)
	if err != nil || len(data) >= max {
		return ErrProtocol
	}
	data = append(data, '\n')
	if n, err := out.Write(data); err != nil || n != len(data) {
		return ErrTransport
	}
	return nil
}

func readFrame(in *bufio.Reader, max int) (wireObject, error) {
	data, err := in.ReadSlice('\n')
	if len(data) > max || errors.Is(err, bufio.ErrBufferFull) || errors.Is(err, io.EOF) && len(data) != 0 {
		return nil, ErrProtocol
	}
	if err != nil {
		return nil, ErrTransport
	}
	return decodeObject(data[:len(data)-1])
}

func decodeObject(data []byte) (wireObject, error) {
	if !utf8.Valid(data) {
		return nil, ErrProtocol
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, ErrProtocol
	}
	obj := make(wireObject)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || obj[key] != nil {
			return nil, ErrProtocol
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, ErrProtocol
		}
		obj[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, ErrProtocol
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, ErrProtocol
	}
	return obj, nil
}

func wireString(raw json.RawMessage) (string, bool) {
	var s *string
	if json.Unmarshal(raw, &s) != nil || s == nil {
		return "", false
	}
	return *s, true
}

func validRefusal(frame wireObject) bool {
	code, ok := wireString(frame["code"])
	_, messageOK := wireString(frame["message"])
	return ok && code != "" && messageOK
}
