// Event-stream framing as in @deepseek-ai/dsh-llm-deepseek 0.2.2-rc.5 (MIT) sse.ts.
// See THIRD_PARTY_NOTICES.

package llm

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

// sseFrame is one dispatched server-sent event.
type sseFrame struct {
	event string
	data  string
}

// sseReader parses text/event-stream per the WHATWG rules dsh's
// eventsource-parser follows: lines end in LF, CRLF or CR; a blank line dispatches;
// `data` lines join with LF; comments and unknown fields are skipped; a frame
// without data is not dispatched.
type sseReader struct {
	scanner   *bufio.Scanner
	activity  func()
	firstLine bool
}

const maxSSELine = 16 << 20

func newSSEReader(body io.Reader, activity func()) *sseReader {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSELine)
	scanner.Split(scanSSELines)
	return &sseReader{scanner: scanner, activity: activity, firstLine: true}
}

// next returns the next frame, or io.EOF at the end of the body. A frame still
// open at the end of the body is dropped, as the parser does.
func (r *sseReader) next() (sseFrame, error) {
	var frame sseFrame
	var data strings.Builder
	hasData := false
	for r.scanner.Scan() {
		line := r.scanner.Text()
		if r.firstLine {
			r.firstLine = false
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		if line == "" {
			if hasData {
				frame.data = data.String()
				return frame, nil
			}
			frame = sseFrame{}
			continue
		}
		if strings.HasPrefix(line, ":") {
			if r.activity != nil {
				r.activity()
			}
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found {
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "event":
			frame.event = value
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		}
	}
	if err := r.scanner.Err(); err != nil {
		return sseFrame{}, err
	}
	return sseFrame{}, io.EOF
}

// scanSSELines splits on LF, CRLF or a lone CR.
func scanSSELines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\r' {
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if !atEOF {
				return 0, nil, nil // a CRLF may straddle reads
			}
		}
		return i + 1, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}
