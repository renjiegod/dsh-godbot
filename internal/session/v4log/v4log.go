// Package v4log reads dsh session logs (format version 4) the way dsh 0.2.2-rc.5
// reads them: @deepseek-ai/dsh-session-persistence-jsonl, format.ts and zstd.ts.
//
// A log is `session.v4.jsonl` or `session.v4.jsonl.zstd` in a session directory. The
// first line is the session header; every following line is one event
// `{"type","seq","time","data",…}`. The compressed form is a concatenation of
// independently decodable Zstandard frames whose first frame holds exactly the
// header line. dsh tolerates a crash mid-write: a structurally incomplete final
// frame yields the complete lines it decodes to, and a final line without a newline
// is a torn tail. Both are dropped and reported, never an error.
package v4log

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// FormatVersion is the only session format this package reads.
const FormatVersion = 4

const zstdMagic = 0xFD2FB528

// Header is the session header line. Raw keeps it verbatim.
type Header struct {
	ID              string          `json:"id"`
	Version         int             `json:"version"`
	CreatedAt       int64           `json:"createdAt"`
	Cwd             string          `json:"cwd"`
	ParentSession   string          `json:"parentSession,omitempty"`
	DelegationDepth int             `json:"delegationDepth"`
	Raw             json.RawMessage `json:"-"`
}

// Event is one committed event line. Raw keeps the whole line verbatim, so fields
// beyond these (and any a later dsh adds) survive an import.
type Event struct {
	Type string          `json:"type"`
	Seq  int64           `json:"seq"`
	Time int64           `json:"time"`
	Data json.RawMessage `json:"data"`
	Raw  json.RawMessage `json:"-"`
}

// Log is a decoded session log.
type Log struct {
	Path   string
	Header Header
	Events []Event
	// What a crash left behind and the reader dropped, as dsh does.
	TornFrame bool // the final Zstandard frame was incomplete
	TornTail  int  // bytes of a final line without a newline
	// Lines after an unparsable committed line. dsh stops reading there unless a
	// later turn/end makes the log corrupt; the events before it stand.
	Suppressed int
	FirstIssue string
}

// ErrCorrupt marks a log dsh itself refuses to read.
var ErrCorrupt = errors.New("corrupt session log")

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

// Find returns the log file in a session directory: the compressed form when present.
func Find(dir string) (string, error) {
	for _, name := range []string{"session.v4.jsonl.zstd", "session.v4.jsonl"} {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", fmt.Errorf("no session.v4 log in %s", dir)
}

// ReadFile decodes one log file.
func ReadFile(path string) (*Log, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var log *Log
	if strings.HasSuffix(path, ".zstd") {
		log, err = decodeZstd(data)
	} else {
		log, err = decodePlain(data)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	log.Path = path
	return log, nil
}

// Decode reads a log held in memory; name says which form it is
// (session.v4.jsonl.zstd or session.v4.jsonl).
func Decode(name string, data []byte) (*Log, error) {
	if strings.HasSuffix(name, ".zstd") {
		return decodeZstd(data)
	}
	return decodePlain(data)
}

// frame is a structurally complete Zstandard frame [start, end).
type frame struct{ start, end int }

// scanFrames locates complete frames without decompressing them (zstd.ts
// scanZstdFrames). torn is the start of an incomplete final frame, or -1.
func scanFrames(buf []byte) (frames []frame, torn int, err error) {
	offset := 0
	for offset < len(buf) {
		start := offset
		if len(buf)-offset < 4 {
			return frames, start, nil
		}
		if binary.LittleEndian.Uint32(buf[offset:]) != zstdMagic {
			return nil, -1, corrupt("invalid Zstandard frame magic at byte %d", offset)
		}
		offset += 4
		if offset == len(buf) {
			return frames, start, nil
		}
		descriptor := buf[offset]
		offset++
		if descriptor&0x18 != 0 {
			return nil, -1, corrupt("reserved Zstandard frame-header bit at byte %d", offset-1)
		}
		contentSizeFlag := descriptor >> 6
		singleSegment := descriptor&0x20 != 0
		checksum := descriptor&0x04 != 0
		dictionaryBytes := int(descriptor & 0x03)
		if dictionaryBytes == 3 {
			dictionaryBytes = 4
		}
		contentSizeBytes := 0
		if contentSizeFlag == 0 {
			if singleSegment {
				contentSizeBytes = 1
			}
		} else {
			contentSizeBytes = 1 << contentSizeFlag
		}
		remaining := dictionaryBytes + contentSizeBytes
		if !singleSegment {
			remaining++
		}
		if len(buf)-offset < remaining {
			return frames, start, nil
		}
		offset += remaining
		for {
			if len(buf)-offset < 3 {
				return frames, start, nil
			}
			header := int(buf[offset]) | int(buf[offset+1])<<8 | int(buf[offset+2])<<16
			offset += 3
			last := header&1 != 0
			blockType := (header >> 1) & 0x03
			blockSize := header >> 3
			if blockType == 0x03 {
				return nil, -1, corrupt("reserved Zstandard block type at byte %d", offset-3)
			}
			payload := blockSize
			if blockType == 0x01 {
				payload = 1
			}
			if len(buf)-offset < payload {
				return frames, start, nil
			}
			offset += payload
			if last {
				break
			}
		}
		if checksum {
			if len(buf)-offset < 4 {
				return frames, start, nil
			}
			offset += 4
		}
		frames = append(frames, frame{start, offset})
	}
	return frames, -1, nil
}

var decoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(1<<31))

func decodeZstd(buf []byte) (*Log, error) {
	frames, torn, err := scanFrames(buf)
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, corrupt("no complete header frame")
	}
	head, err := decoder.DecodeAll(buf[frames[0].start:frames[0].end], nil)
	if err != nil {
		return nil, corrupt("header frame: %v", err)
	}
	if len(head) == 0 || bytes.IndexByte(head, '\n') != len(head)-1 {
		return nil, corrupt("first frame is not exactly one header line")
	}
	var body bytes.Buffer
	for _, f := range frames[1:] {
		plain, err := decoder.DecodeAll(buf[f.start:f.end], nil)
		if err != nil {
			return nil, corrupt("frame at byte %d: %v", f.start, err)
		}
		body.Write(plain)
	}
	tornFrame := torn >= 0
	if tornFrame {
		// The complete lines of an interrupted frame are kept (dsh decompressZstdPrefix).
		body.Write(prefixOf(buf[torn:]))
	}
	log, err := parse(head, body.Bytes())
	if err != nil {
		return nil, err
	}
	log.TornFrame = tornFrame
	return log, nil
}

// prefixOf decodes what it can of an incomplete frame.
func prefixOf(partial []byte) []byte {
	reader, err := zstd.NewReader(bytes.NewReader(partial), zstd.WithDecoderConcurrency(1), zstd.IgnoreChecksum(true))
	if err != nil {
		return nil
	}
	defer reader.Close()
	var out bytes.Buffer
	_, _ = io.Copy(&out, reader)
	return out.Bytes()
}

func decodePlain(buf []byte) (*Log, error) {
	newline := bytes.IndexByte(buf, '\n')
	if newline < 0 {
		return nil, corrupt("empty or header-less session log")
	}
	return parse(buf[:newline+1], buf[newline+1:])
}

func parse(headerLine, body []byte) (*Log, error) {
	log := &Log{}
	line := bytes.TrimSuffix(headerLine, []byte("\n"))
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil || fields == nil {
		return nil, corrupt("header line is not a JSON object")
	}
	var kind string
	if err := json.Unmarshal(fields["type"], &kind); err != nil || kind != "session" {
		return nil, corrupt("first line is not a session header")
	}
	if err := json.Unmarshal(line, &log.Header); err != nil {
		return nil, corrupt("header: %v", err)
	}
	if log.Header.Version != FormatVersion {
		return nil, fmt.Errorf("session %s has format version %d; this reader takes %d", log.Header.ID, log.Header.Version, FormatVersion)
	}
	if log.Header.ID == "" {
		return nil, corrupt("header has no id")
	}
	log.Header.Raw = append(json.RawMessage(nil), line...)

	lineNo := 0
	for len(body) > 0 {
		newline := bytes.IndexByte(body, '\n')
		if newline < 0 {
			log.TornTail = len(body)
			break
		}
		raw := body[:newline]
		body = body[newline+1:]
		lineNo++
		var event Event
		err := json.Unmarshal(raw, &event)
		if err == nil && event.Type == "" {
			err = errors.New("event has no type")
		}
		if log.FirstIssue != "" {
			// After an unparsable line dsh keeps the prefix, unless the log goes on to
			// commit a turn end, which makes it corrupt.
			if err == nil && event.Type == "turn/end" {
				return nil, corrupt("%s, followed by a committed turn/end", log.FirstIssue)
			}
			log.Suppressed++
			continue
		}
		if err != nil {
			log.FirstIssue = fmt.Sprintf("unparsable committed event at line %d", lineNo)
			log.Suppressed++
			continue
		}
		if n := len(log.Events); n > 0 && event.Seq <= log.Events[n-1].Seq {
			return nil, corrupt("event seq %d at line %d does not follow %d", event.Seq, lineNo, log.Events[n-1].Seq)
		}
		event.Raw = append(json.RawMessage(nil), raw...)
		log.Events = append(log.Events, event)
	}
	return log, nil
}

// FrameStarts returns the byte offset of each complete Zstandard frame in a
// compressed log, for tools that inspect or repair one.
func FrameStarts(data []byte) ([]int, error) {
	frames, _, err := scanFrames(data)
	starts := make([]int, len(frames))
	for i, f := range frames {
		starts[i] = f.start
	}
	return starts, err
}
