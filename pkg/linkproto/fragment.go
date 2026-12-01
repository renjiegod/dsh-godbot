package linkproto

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// DSBF fragments: a message longer than SecureFragmentChunkBytes is split before Noise
// encryption, because one Noise transport message holds at most 65,535 bytes.
//
//	0..3  "DSBF"
//	4     version 1
//	5..8  message id (uint32, big endian, never 0)
//	9..10 index
//	11..12 total
//	13..16 total bytes
const (
	fragmentVersion          = 1
	fragmentHeaderBytes      = 17
	maxInFlightSecureMessage = 8
)

var fragmentMagic = []byte("DSBF")

var (
	errFragmentTooLarge = errors.New("linkproto: secure message exceeds the reassembly limit")
	errFragmentHeader   = errors.New("linkproto: invalid secure fragment header")
	errFragmentMeta     = errors.New("linkproto: invalid secure fragment metadata")
	errFragmentLength   = errors.New("linkproto: invalid secure fragment length")
	errFragmentSequence = errors.New("linkproto: invalid secure fragment sequence")
	errMessageLength    = errors.New("linkproto: invalid secure message length")
)

type assembly struct {
	total      int
	totalBytes int
	received   int
	chunks     [][]byte
}

// SecureMessageCodec splits plaintext before encryption and joins it after decryption.
// One codec serves one direction of one tunnel; it is not safe for concurrent use.
type SecureMessageCodec struct {
	nextMessageID uint32
	assemblies    map[uint32]*assembly
}

// Encode returns the plaintext frames of one message: the message itself when it fits,
// or its DSBF fragments.
func (c *SecureMessageCodec) Encode(message []byte) ([][]byte, error) {
	if len(message) > MaxSecureMessageBytes {
		return nil, errFragmentTooLarge
	}
	if len(message) <= SecureFragmentChunkBytes {
		return [][]byte{message}, nil
	}
	if c.nextMessageID == 0 {
		c.nextMessageID = 1
	}
	messageID := c.nextMessageID
	if messageID == 0xffffffff {
		c.nextMessageID = 1
	} else {
		c.nextMessageID = messageID + 1
	}
	total := (len(message) + SecureFragmentChunkBytes - 1) / SecureFragmentChunkBytes
	frames := make([][]byte, 0, total)
	for index := 0; index < total; index++ {
		start := index * SecureFragmentChunkBytes
		end := min(len(message), start+SecureFragmentChunkBytes)
		frame := make([]byte, fragmentHeaderBytes+end-start)
		copy(frame, fragmentMagic)
		frame[4] = fragmentVersion
		binary.BigEndian.PutUint32(frame[5:], messageID)
		binary.BigEndian.PutUint16(frame[9:], uint16(index))
		binary.BigEndian.PutUint16(frame[11:], uint16(total))
		binary.BigEndian.PutUint32(frame[13:], uint32(len(message)))
		copy(frame[fragmentHeaderBytes:], message[start:end])
		frames = append(frames, frame)
	}
	return frames, nil
}

// Decode takes one decrypted frame. It returns the message once it is whole, nil while
// fragments are still missing, and the frame itself when it is not a fragment.
func (c *SecureMessageCodec) Decode(frame []byte) ([]byte, error) {
	if !bytes.HasPrefix(frame, fragmentMagic) {
		return frame, nil
	}
	if len(frame) < fragmentHeaderBytes || frame[4] != fragmentVersion {
		return nil, errFragmentHeader
	}
	messageID := binary.BigEndian.Uint32(frame[5:])
	index := int(binary.BigEndian.Uint16(frame[9:]))
	total := int(binary.BigEndian.Uint16(frame[11:]))
	totalBytes := int(binary.BigEndian.Uint32(frame[13:]))
	if messageID == 0 || total < 2 || index >= total || totalBytes <= SecureFragmentChunkBytes ||
		totalBytes > MaxSecureMessageBytes || total != (totalBytes+SecureFragmentChunkBytes-1)/SecureFragmentChunkBytes {
		return nil, errFragmentMeta
	}
	expected := min(SecureFragmentChunkBytes, totalBytes-index*SecureFragmentChunkBytes)
	chunk := frame[fragmentHeaderBytes:]
	if len(chunk) != expected {
		return nil, errFragmentLength
	}
	if c.assemblies == nil {
		c.assemblies = map[uint32]*assembly{}
	}
	a := c.assemblies[messageID]
	if a == nil {
		if index != 0 || len(c.assemblies) >= maxInFlightSecureMessage {
			return nil, errFragmentSequence
		}
		a = &assembly{total: total, totalBytes: totalBytes}
		c.assemblies[messageID] = a
	}
	if a.total != total || a.totalBytes != totalBytes || index != len(a.chunks) {
		delete(c.assemblies, messageID)
		return nil, errFragmentSequence
	}
	a.chunks = append(a.chunks, append([]byte(nil), chunk...))
	a.received += len(chunk)
	if len(a.chunks) < total {
		return nil, nil
	}
	delete(c.assemblies, messageID)
	if a.received != totalBytes {
		return nil, errMessageLength
	}
	message := make([]byte, 0, totalBytes)
	for _, part := range a.chunks {
		message = append(message, part...)
	}
	return message, nil
}

// Reset forgets partial messages and restarts message ids.
func (c *SecureMessageCodec) Reset() {
	c.nextMessageID = 1
	c.assemblies = nil
}
