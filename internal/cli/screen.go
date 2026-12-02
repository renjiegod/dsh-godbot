package cli

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Screen is the visible grid of a terminal, as far as Godbot reads it back: the
// host checks what a CLI shows (Claude Code's folder trust prompt) the way the JS
// host reads its headless xterm (src/host/terminal-service.js, claude-folder-trust.js).
// It follows printing with deferred wrap, the cursor controls, erasing and
// scrolling that full-screen CLIs draw with; colours, modes and the alternate
// screen are read and dropped.
type Screen struct {
	cols, rows int
	cells      [][]rune
	wrapped    []bool // the row goes on from the row above (auto-wrap)
	x, y       int
	pending    bool // the cursor sits past the last column: the next character wraps
	saved      [2]int
	top, bot   int // scroll region
	state      int
	params     []byte
	partial    []byte // an incomplete UTF-8 sequence from the last write
}

const (
	stateGround = iota
	stateEscape
	stateCSI
	stateOSC
	stateOSCEscape
	stateCharset
	stateString // DCS, SOS, PM, APC: skipped to ST
	stateStringEscape
)

// NewScreen returns a blank screen of cols×rows.
func NewScreen(cols, rows int) *Screen {
	s := &Screen{}
	s.Resize(cols, rows)
	return s
}

// Resize changes the grid, keeping what fits.
func (s *Screen) Resize(cols, rows int) {
	cols, rows = max(cols, 1), max(rows, 1)
	cells := make([][]rune, rows)
	wrapped := make([]bool, rows)
	for y := range cells {
		cells[y] = blankRow(cols)
		if y < len(s.cells) {
			copy(cells[y], s.cells[y])
			wrapped[y] = s.wrapped[y]
		}
	}
	s.cols, s.rows, s.cells, s.wrapped = cols, rows, cells, wrapped
	s.top, s.bot = 0, rows-1
	s.x, s.y = min(s.x, cols-1), min(s.y, rows-1)
	s.pending = false
}

func blankRow(cols int) []rune {
	row := make([]rune, cols)
	for i := range row {
		row[i] = ' '
	}
	return row
}

// Write feeds output bytes to the screen.
func (s *Screen) Write(data []byte) {
	if len(s.partial) > 0 {
		data = append(append([]byte{}, s.partial...), data...)
		s.partial = nil
	}
	for i := 0; i < len(data); {
		b := data[i]
		if s.state != stateGround || b < 0x80 {
			s.byte(b)
			i++
			continue
		}
		if !utf8.FullRune(data[i:]) {
			s.partial = append([]byte{}, data[i:]...)
			return
		}
		r, size := utf8.DecodeRune(data[i:])
		s.print(r)
		i += size
	}
}

func (s *Screen) byte(b byte) {
	switch s.state {
	case stateEscape:
		s.escape(b)
		return
	case stateCSI:
		if b >= 0x40 && b <= 0x7e {
			s.csi(b)
			s.state = stateGround
		} else if len(s.params) < 64 {
			s.params = append(s.params, b)
		}
		return
	case stateOSC:
		if b == 0x07 {
			s.state = stateGround
		} else if b == 0x1b {
			s.state = stateOSCEscape
		}
		return
	case stateOSCEscape:
		s.state = stateGround
		if b != '\\' {
			s.byte(b)
		}
		return
	case stateString:
		if b == 0x1b {
			s.state = stateStringEscape
		}
		return
	case stateStringEscape:
		s.state = stateGround
		if b != '\\' {
			s.state = stateString
		}
		return
	case stateCharset:
		s.state = stateGround
		return
	}
	switch b {
	case 0x1b:
		s.state = stateEscape
	case '\r':
		s.x, s.pending = 0, false
	case '\n', 0x0b, 0x0c:
		s.lineFeed()
	case '\b':
		if s.x > 0 {
			s.x--
		}
		s.pending = false
	case '\t':
		s.x = min((s.x/8+1)*8, s.cols-1)
	default:
		if b >= 0x20 && b != 0x7f {
			s.print(rune(b))
		}
	}
}

func (s *Screen) escape(b byte) {
	s.state = stateGround
	switch b {
	case '[':
		s.state, s.params = stateCSI, s.params[:0]
	case ']':
		s.state = stateOSC
	case 'P', 'X', '^', '_':
		s.state = stateString
	case '(', ')', '*', '+', '#', '%':
		s.state = stateCharset
	case '7':
		s.saved = [2]int{s.x, s.y}
	case '8':
		s.x, s.y, s.pending = s.saved[0], s.saved[1], false
	case 'D':
		s.lineFeed()
	case 'E':
		s.x = 0
		s.lineFeed()
	case 'M':
		if s.y == s.top {
			s.scrollDown(1)
		} else if s.y > 0 {
			s.y--
		}
		s.pending = false
	case 'c':
		*s = *NewScreen(s.cols, s.rows)
	}
}

func (s *Screen) lineFeed() {
	s.pending = false
	if s.y == s.bot {
		s.scrollUp(1)
		return
	}
	if s.y < s.rows-1 {
		s.y++
	}
}

func (s *Screen) scrollUp(n int) {
	for range n {
		copy(s.cells[s.top:s.bot], s.cells[s.top+1:s.bot+1])
		copy(s.wrapped[s.top:s.bot], s.wrapped[s.top+1:s.bot+1])
		s.cells[s.bot], s.wrapped[s.bot] = blankRow(s.cols), false
	}
}

func (s *Screen) scrollDown(n int) {
	for range n {
		copy(s.cells[s.top+1:s.bot+1], s.cells[s.top:s.bot])
		copy(s.wrapped[s.top+1:s.bot+1], s.wrapped[s.top:s.bot])
		s.cells[s.top], s.wrapped[s.top] = blankRow(s.cols), false
	}
}

func (s *Screen) print(r rune) {
	width := runeWidth(r)
	if width == 0 {
		return
	}
	if s.pending || s.x+width > s.cols {
		s.x, s.pending = 0, false
		s.lineFeed()
		s.wrapped[s.y] = true
	}
	s.cells[s.y][s.x] = r
	if width == 2 && s.x+1 < s.cols {
		s.cells[s.y][s.x+1] = 0
	}
	if s.x+width >= s.cols {
		s.x, s.pending = s.cols-1, true
	} else {
		s.x += width
	}
}

// runeWidth is a character's column count: East Asian wide and fullwidth ones
// take two, combining marks none.
func runeWidth(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case r >= 0x300 && r <= 0x36f, r == 0x200b, r == 0x200d, r >= 0xfe00 && r <= 0xfe0f:
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0x303e, r >= 0x3041 && r <= 0x33ff,
		r >= 0x3400 && r <= 0x4dbf, r >= 0x4e00 && r <= 0x9fff, r >= 0xa000 && r <= 0xa4cf,
		r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f,
		r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1f64f,
		r >= 0x1f900 && r <= 0x1f9ff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func (s *Screen) csi(final byte) {
	raw := string(s.params)
	private := strings.HasPrefix(raw, "?") || strings.HasPrefix(raw, ">") || strings.HasPrefix(raw, "=")
	raw = strings.TrimLeft(raw, "?>=")
	var args []int
	for _, field := range strings.Split(raw, ";") {
		n, _ := strconv.Atoi(strings.TrimRight(field, " !\"$'"))
		args = append(args, n)
	}
	arg := func(i, fallback int) int {
		if i < len(args) && args[i] > 0 {
			return args[i]
		}
		return fallback
	}
	if private {
		return
	}
	s.pending = false
	switch final {
	case 'A':
		s.y = max(s.y-arg(0, 1), 0)
	case 'B', 'e':
		s.y = min(s.y+arg(0, 1), s.rows-1)
	case 'C', 'a':
		s.x = min(s.x+arg(0, 1), s.cols-1)
	case 'D':
		s.x = max(s.x-arg(0, 1), 0)
	case 'E':
		s.x, s.y = 0, min(s.y+arg(0, 1), s.rows-1)
	case 'F':
		s.x, s.y = 0, max(s.y-arg(0, 1), 0)
	case 'G', '`':
		s.x = min(arg(0, 1), s.cols) - 1
	case 'd':
		s.y = min(arg(0, 1), s.rows) - 1
	case 'H', 'f':
		s.y, s.x = min(arg(0, 1), s.rows)-1, min(arg(1, 1), s.cols)-1
	case 'J':
		switch arg(0, 0) {
		case 0:
			s.clearRow(s.y, s.x, s.cols)
			for y := s.y + 1; y < s.rows; y++ {
				s.clearRow(y, 0, s.cols)
			}
		case 1:
			for y := 0; y < s.y; y++ {
				s.clearRow(y, 0, s.cols)
			}
			s.clearRow(s.y, 0, s.x+1)
		default:
			for y := range s.rows {
				s.clearRow(y, 0, s.cols)
			}
		}
	case 'K':
		switch arg(0, 0) {
		case 0:
			s.clearRow(s.y, s.x, s.cols)
		case 1:
			s.clearRow(s.y, 0, s.x+1)
		default:
			s.clearRow(s.y, 0, s.cols)
		}
	case 'X':
		s.clearRow(s.y, s.x, min(s.x+arg(0, 1), s.cols))
	case 'P':
		row := s.cells[s.y]
		n := min(arg(0, 1), s.cols-s.x)
		copy(row[s.x:], row[s.x+n:])
		for i := s.cols - n; i < s.cols; i++ {
			row[i] = ' '
		}
	case '@':
		row := s.cells[s.y]
		n := min(arg(0, 1), s.cols-s.x)
		copy(row[s.x+n:], row[s.x:s.cols-n])
		for i := s.x; i < s.x+n; i++ {
			row[i] = ' '
		}
	case 'L', 'M':
		if s.y < s.top || s.y > s.bot {
			return
		}
		top := s.top
		s.top = s.y
		if final == 'L' {
			s.scrollDown(min(arg(0, 1), s.bot-s.y+1))
		} else {
			s.scrollUp(min(arg(0, 1), s.bot-s.y+1))
		}
		s.top = top
		s.x = 0
	case 'S':
		s.scrollUp(min(arg(0, 1), s.bot-s.top+1))
	case 'T':
		s.scrollDown(min(arg(0, 1), s.bot-s.top+1))
	case 'r':
		top, bot := arg(0, 1)-1, arg(1, s.rows)-1
		if top < bot && bot < s.rows {
			s.top, s.bot = top, bot
			s.x, s.y = 0, 0
		}
	case 's':
		s.saved = [2]int{s.x, s.y}
	case 'u':
		s.x, s.y = s.saved[0], s.saved[1]
	}
}

func (s *Screen) clearRow(y, from, to int) {
	row := s.cells[y]
	for x := max(from, 0); x < min(to, s.cols); x++ {
		row[x] = ' '
	}
	if from <= 0 && to >= s.cols {
		s.wrapped[y] = false
	}
}

// Lines is the visible screen as claude-folder-trust.js screenLines reads it: a
// wrapped row joins the line it goes on from, each line is trimmed, and empty
// lines and horizontal rules are left out.
func (s *Screen) Lines() []string {
	var lines []string
	for y := range s.rows {
		var b strings.Builder
		for _, r := range s.cells[y] {
			if r != 0 {
				b.WriteRune(r)
			}
		}
		text := b.String()
		if y+1 >= s.rows || !s.wrapped[y+1] {
			text = strings.TrimRight(text, " ")
		}
		if s.wrapped[y] && len(lines) > 0 {
			lines[len(lines)-1] += text
		} else {
			lines = append(lines, text)
		}
	}
	out := lines[:0]
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && strings.Trim(line, "─") != "" {
			out = append(out, line)
		}
	}
	return out
}

// Text is the screen's rows, for a reader that rebuilds a terminal from it.
func (s *Screen) Text() string {
	rows := make([]string, s.rows)
	for y := range s.rows {
		var b strings.Builder
		for _, r := range s.cells[y] {
			if r != 0 {
				b.WriteRune(r)
			}
		}
		rows[y] = strings.TrimRight(b.String(), " ")
	}
	return strings.Join(rows, "\r\n")
}
