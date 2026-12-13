package term

import "testing"

func TestParseKeySequences(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		wantKey  Key
		wantRune rune
		wantCons int
		wantMore bool
	}{
		{"ascii", []byte("a"), KeyRune, 'a', 1, false},
		{"utf8", []byte("é"), KeyRune, 'é', 2, false},
		{"utf8_partial", []byte{0xc3}, KeyNone, 0, 0, true},
		{"enter", []byte{'\r'}, KeyEnter, 0, 1, false},
		{"ctrl_j", []byte{'\n'}, KeyCtrlJ, 0, 1, false},
		{"ctrl_c", []byte{0x03}, KeyCtrlC, 0, 1, false},
		{"lone_esc_waits", []byte{0x1b}, KeyNone, 0, 0, true},
		{"up_csi", []byte("\x1b[A"), KeyUp, 0, 3, false},
		{"down_ss3", []byte("\x1bOB"), KeyDown, 0, 3, false},
		{"shift_tab", []byte("\x1b[Z"), KeyShiftTab, 0, 3, false},
		{"pgdn", []byte("\x1b[6~"), KeyPgDn, 0, 4, false},
		{"alt_up", []byte("\x1b[1;3A"), KeyAltUp, 0, 6, false},
		{"mouse_scroll_up", []byte("\x1b[<64;12;5M"), KeyMouseScrollUp, 0, 11, false},
		{"mouse_click", []byte("\x1b[<0;15;8M"), KeyMouseClick, 0, 10, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev, cons, more := ParseKey(tc.input)
			if more != tc.wantMore {
				t.Fatalf("needMore=%v, want %v", more, tc.wantMore)
			}
			if cons != tc.wantCons {
				t.Fatalf("consumed=%d, want %d", cons, tc.wantCons)
			}
			if ev.Key != tc.wantKey || ev.Rune != tc.wantRune {
				t.Fatalf("got (%v, %q), want (%v, %q)", ev.Key, ev.Rune, tc.wantKey, tc.wantRune)
			}
		})
	}
}

func TestStringWidth(t *testing.T) {
	if w := StringWidth("hello"); w != 5 {
		t.Fatalf("expected 5, got %d", w)
	}
	if w := StringWidth("日本語"); w != 6 {
		t.Fatalf("expected 6 for 3 CJK chars, got %d", w)
	}
}
