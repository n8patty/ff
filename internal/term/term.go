package term

import (
	"bytes"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Key represents a parsed terminal key or event type.
type Key int

const (
	KeyNone Key = iota
	KeyRune
	KeyEnter
	KeyEsc
	KeyTab
	KeyShiftTab
	KeyBackspace
	KeyAltBackspace
	KeyDelete
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPgUp
	KeyPgDn
	KeyAltUp
	KeyAltDown
	KeyShiftUp
	KeyShiftDown
	KeyAltLeft
	KeyAltRight
	KeyCtrlLeft
	KeyCtrlRight
	KeyAltB
	KeyAltF
	KeyAltD
	KeyCtrlA
	KeyCtrlB
	KeyCtrlC
	KeyCtrlD
	KeyCtrlE
	KeyCtrlF
	KeyCtrlG
	KeyCtrlH
	KeyCtrlJ
	KeyCtrlK
	KeyCtrlL
	KeyCtrlN
	KeyCtrlP
	KeyCtrlQ
	KeyCtrlT
	KeyCtrlU
	KeyCtrlW
	KeyCtrlSlash
	KeyMouseScrollUp
	KeyMouseScrollDown
	KeyMouseClick
	KeyResize
)

// Event represents an input or terminal resize event.
type Event struct {
	Key    Key
	Rune   rune
	MouseX int
	MouseY int
	Width  int
	Height int
}

// TTY manages raw terminal I/O via /dev/tty.
type TTY struct {
	f         *os.File
	saved     *termState
	events    chan Event
	sigCh     chan os.Signal
	closeOnce sync.Once
	closed    chan struct{}
	altScreen bool
	mouse     bool
}

// Open opens /dev/tty and puts it into raw mode.
func Open(altScreen, enableMouse bool) (*TTY, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	saved, err := makeRaw(int(f.Fd()))
	if err != nil {
		f.Close()
		return nil, err
	}

	t := &TTY{
		f:         f,
		saved:     saved,
		events:    make(chan Event, 128),
		sigCh:     make(chan os.Signal, 4),
		closed:    make(chan struct{}),
		altScreen: altScreen,
		mouse:     enableMouse,
	}

	var initSeq bytes.Buffer
	if altScreen {
		initSeq.WriteString("\x1b[?1049h") // enter alternate screen
	}
	initSeq.WriteString("\x1b[?2004h") // enable bracketed paste
	if enableMouse {
		initSeq.WriteString("\x1b[?1000h\x1b[?1006h") // basic mouse + SGR coordinates
	}
	_, _ = f.Write(initSeq.Bytes())

	signal.Notify(t.sigCh, syscall.SIGWINCH)
	go t.watchResize()
	go t.readLoop()

	return t, nil
}

// Events returns the channel of terminal input and resize events.
func (t *TTY) Events() <-chan Event {
	return t.events
}

// Size returns the current terminal width and height.
func (t *TTY) Size() (int, int) {
	w, h, _ := GetSize(int(t.f.Fd()))
	return w, h
}

// Write writes raw bytes directly to /dev/tty.
func (t *TTY) Write(p []byte) (int, error) {
	return t.f.Write(p)
}

// Close restores terminal state and closes /dev/tty.
func (t *TTY) Close() {
	t.closeOnce.Do(func() {
		close(t.closed)
		signal.Stop(t.sigCh)

		var endSeq bytes.Buffer
		endSeq.WriteString("\x1b[0m\x1b[?25h") // reset SGR + show cursor
		if t.mouse {
			endSeq.WriteString("\x1b[?1006l\x1b[?1000l")
		}
		endSeq.WriteString("\x1b[?2004l") // disable bracketed paste
		if t.altScreen {
			endSeq.WriteString("\x1b[?1049l") // leave alternate screen
		}
		_, _ = t.f.Write(endSeq.Bytes())

		_ = restoreTerm(int(t.f.Fd()), t.saved)
		_ = t.f.Close()
	})
}

func (t *TTY) watchResize() {
	for {
		select {
		case <-t.closed:
			return
		case <-t.sigCh:
			w, h := t.Size()
			select {
			case t.events <- Event{Key: KeyResize, Width: w, Height: h}:
			default:
			}
		}
	}
}

func (t *TTY) readLoop() {
	// Channel decouples blocking Read() from escape-timeout disambiguation.
	type chunk struct {
		data []byte
		err  error
	}
	rawCh := make(chan chunk, 8)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := t.f.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case rawCh <- chunk{data: cp}:
				case <-t.closed:
					return
				}
			}
			if err != nil {
				select {
				case rawCh <- chunk{err: err}:
				case <-t.closed:
				}
				return
			}
		}
	}()

	var pending []byte
	inPaste := false
	escTimer := time.NewTimer(time.Hour)
	if !escTimer.Stop() {
		select {
		case <-escTimer.C:
		default:
		}
	}
	escWaiting := false

	emit := func(ev Event) {
		select {
		case t.events <- ev:
		case <-t.closed:
		}
	}

	for {
		// Decode as many complete events from pending as possible.
		for len(pending) > 0 {
			if inPaste {
				// Look for end-of-paste marker \x1b[201~
				endMarker := []byte("\x1b[201~")
				if idx := bytes.Index(pending, endMarker); idx >= 0 {
					for _, r := range string(pending[:idx]) {
						if r >= 0x20 || r == '\t' {
							emit(Event{Key: KeyRune, Rune: r})
						}
					}
					pending = pending[idx+len(endMarker):]
					inPaste = false
					continue
				}
				// Wait for more bytes if pending might hold partial endMarker
				if bytes.Contains(pending, []byte{0x1b}) {
					break
				}
				for _, r := range string(pending) {
					if r >= 0x20 || r == '\t' {
						emit(Event{Key: KeyRune, Rune: r})
					}
				}
				pending = pending[:0]
				break
			}

			// Check bracketed paste start \x1b[200~
			if bytes.HasPrefix(pending, []byte("\x1b[200~")) {
				pending = pending[6:]
				inPaste = true
				continue
			}

			ev, consumed, needMore := ParseKey(pending)
			if needMore {
				break
			}
			pending = pending[consumed:]
			if ev.Key != KeyNone {
				emit(ev)
			}
		}

		// If pending has a lone ESC (or incomplete escape sequence), start a short timer
		// so a standalone Escape keypress is delivered promptly.
		if len(pending) > 0 && pending[0] == 0x1b {
			if !escWaiting {
				escTimer.Reset(25 * time.Millisecond)
				escWaiting = true
			}
		} else if escWaiting {
			if !escTimer.Stop() {
				select {
				case <-escTimer.C:
				default:
				}
			}
			escWaiting = false
		}

		select {
		case <-t.closed:
			return
		case ch := <-rawCh:
			if ch.err != nil {
				return
			}
			pending = append(pending, ch.data...)
		case <-escTimer.C:
			escWaiting = false
			if len(pending) > 0 && pending[0] == 0x1b {
				emit(Event{Key: KeyEsc})
				pending = pending[1:]
			}
		}
	}
}

// ParseKey decodes the next key event from raw terminal input bytes.
// It returns (event, bytesConsumed, needMoreBytes).
func ParseKey(b []byte) (Event, int, bool) {
	if len(b) == 0 {
		return Event{}, 0, true
	}

	c := b[0]

	// Escape sequences
	if c == 0x1b {
		if len(b) == 1 {
			return Event{}, 0, true
		}
		next := b[1]
		switch next {
		case '[':
			return parseCSI(b)
		case 'O':
			if len(b) < 3 {
				return Event{}, 0, true
			}
			switch b[2] {
			case 'A':
				return Event{Key: KeyUp}, 3, false
			case 'B':
				return Event{Key: KeyDown}, 3, false
			case 'C':
				return Event{Key: KeyRight}, 3, false
			case 'D':
				return Event{Key: KeyLeft}, 3, false
			case 'H':
				return Event{Key: KeyHome}, 3, false
			case 'F':
				return Event{Key: KeyEnd}, 3, false
			default:
				return Event{Key: KeyNone}, 3, false
			}
		case 0x7f, 0x08:
			return Event{Key: KeyAltBackspace}, 2, false
		case 'b', 'B':
			return Event{Key: KeyAltB}, 2, false
		case 'f', 'F':
			return Event{Key: KeyAltF}, 2, false
		case 'd', 'D':
			return Event{Key: KeyAltD}, 2, false
		case 0x1b:
			return Event{Key: KeyEsc}, 2, false
		default:
			// Unknown Alt+key: consume 2 bytes
			return Event{Key: KeyNone}, 2, false
		}
	}

	// Control characters (in raw mode Enter sends '\r' (0x0d) and Ctrl-J sends '\n' (0x0a))
	switch c {
	case '\r':
		return Event{Key: KeyEnter}, 1, false
	case '\t':
		return Event{Key: KeyTab}, 1, false
	case 0x7f:
		return Event{Key: KeyBackspace}, 1, false
	case 0x01:
		return Event{Key: KeyCtrlA}, 1, false
	case 0x02:
		return Event{Key: KeyCtrlB}, 1, false
	case 0x03:
		return Event{Key: KeyCtrlC}, 1, false
	case 0x04:
		return Event{Key: KeyCtrlD}, 1, false
	case 0x05:
		return Event{Key: KeyCtrlE}, 1, false
	case 0x06:
		return Event{Key: KeyCtrlF}, 1, false
	case 0x07:
		return Event{Key: KeyCtrlG}, 1, false
	case 0x08:
		return Event{Key: KeyCtrlH}, 1, false
	case 0x0a:
		return Event{Key: KeyCtrlJ}, 1, false
	case 0x0b:
		return Event{Key: KeyCtrlK}, 1, false
	case 0x0c:
		return Event{Key: KeyCtrlL}, 1, false
	case 0x0e:
		return Event{Key: KeyCtrlN}, 1, false
	case 0x10:
		return Event{Key: KeyCtrlP}, 1, false
	case 0x11:
		return Event{Key: KeyCtrlQ}, 1, false
	case 0x14:
		return Event{Key: KeyCtrlT}, 1, false
	case 0x15:
		return Event{Key: KeyCtrlU}, 1, false
	case 0x17:
		return Event{Key: KeyCtrlW}, 1, false
	case 0x1f: // Ctrl-/ or Ctrl-_
		return Event{Key: KeyCtrlSlash}, 1, false
	}

	// Other non-printable control chars
	if c < 0x20 {
		return Event{Key: KeyNone}, 1, false
	}

	// Printable ASCII fast path
	if c < 0x80 {
		return Event{Key: KeyRune, Rune: rune(c)}, 1, false
	}

	// Multi-byte UTF-8 rune
	if !utf8.FullRune(b) {
		if len(b) < 4 {
			return Event{}, 0, true
		}
		return Event{Key: KeyNone}, 1, false
	}
	r, sz := utf8.DecodeRune(b)
	return Event{Key: KeyRune, Rune: r}, sz, false
}

func parseCSI(b []byte) (Event, int, bool) {
	// b[0] == 0x1b, b[1] == '['
	if len(b) < 3 {
		return Event{}, 0, true
	}

	// Find final byte in range 0x40..0x7E
	end := -1
	for i := 2; i < len(b); i++ {
		if b[i] >= 0x40 && b[i] <= 0x7e {
			end = i
			break
		}
		if i > 32 {
			// Malformed sequence
			return Event{Key: KeyNone}, i + 1, false
		}
	}
	if end < 0 {
		return Event{}, 0, true
	}

	seq := string(b[2 : end+1])
	consumed := end + 1

	// SGR Mouse sequence: <btn;x;yM or <btn;x;ym
	if len(seq) > 1 && seq[0] == '<' {
		return parseSGRMouse(seq), consumed, false
	}

	switch seq {
	case "A":
		return Event{Key: KeyUp}, consumed, false
	case "B":
		return Event{Key: KeyDown}, consumed, false
	case "C":
		return Event{Key: KeyRight}, consumed, false
	case "D":
		return Event{Key: KeyLeft}, consumed, false
	case "H", "1~", "7~":
		return Event{Key: KeyHome}, consumed, false
	case "F", "4~", "8~":
		return Event{Key: KeyEnd}, consumed, false
	case "3~":
		return Event{Key: KeyDelete}, consumed, false
	case "5~":
		return Event{Key: KeyPgUp}, consumed, false
	case "6~":
		return Event{Key: KeyPgDn}, consumed, false
	case "Z":
		return Event{Key: KeyShiftTab}, consumed, false
	case "1;2A":
		return Event{Key: KeyShiftUp}, consumed, false
	case "1;2B":
		return Event{Key: KeyShiftDown}, consumed, false
	case "1;3A":
		return Event{Key: KeyAltUp}, consumed, false
	case "1;3B":
		return Event{Key: KeyAltDown}, consumed, false
	case "1;3C":
		return Event{Key: KeyAltRight}, consumed, false
	case "1;3D":
		return Event{Key: KeyAltLeft}, consumed, false
	case "1;5C":
		return Event{Key: KeyCtrlRight}, consumed, false
	case "1;5D":
		return Event{Key: KeyCtrlLeft}, consumed, false
	}

	return Event{Key: KeyNone}, consumed, false
}

func parseSGRMouse(seq string) Event {
	// seq looks like "<64;10;20M" or "<0;10;20m"
	final := seq[len(seq)-1]
	body := seq[1 : len(seq)-1]
	parts := bytes.Split([]byte(body), []byte{';'})
	if len(parts) != 3 {
		return Event{Key: KeyNone}
	}
	btn, err1 := strconv.Atoi(string(parts[0]))
	x, err2 := strconv.Atoi(string(parts[1]))
	y, err3 := strconv.Atoi(string(parts[2]))
	if err1 != nil || err2 != nil || err3 != nil {
		return Event{Key: KeyNone}
	}
	if final == 'M' {
		switch btn {
		case 64:
			return Event{Key: KeyMouseScrollUp, MouseX: x, MouseY: y}
		case 65:
			return Event{Key: KeyMouseScrollDown, MouseX: x, MouseY: y}
		case 0:
			return Event{Key: KeyMouseClick, MouseX: x, MouseY: y}
		}
	}
	return Event{Key: KeyNone}
}

// RuneWidth returns the approximate display cell width of r (0, 1, or 2)
// using only Go standard library Unicode tables.
func RuneWidth(r rune) int {
	if r < 0x20 || r == 0x7f {
		return 0
	}
	if r < 0x80 {
		return 1
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	if r >= 0x1100 && (r <= 0x115f ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1f9ff) ||
		(r >= 0x20000 && r <= 0x3fffd)) {
		return true
	}
	return false
}

// StringWidth returns the terminal column width of s.
func StringWidth(s string) int {
	w := 0
	for _, r := range s {
		w += RuneWidth(r)
	}
	return w
}
