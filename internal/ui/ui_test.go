package ui

import (
	"strings"
	"testing"

	"github.com/n8patty/ff/internal/matcher"
	"github.com/n8patty/ff/internal/store"
)

func TestParsePreviewSpec(t *testing.T) {
	ps := ParsePreviewSpec("down:40%:hidden")
	if ps.Pos != PreviewDown || ps.Percent != 40 || !ps.Hidden {
		t.Fatalf("unexpected PreviewSpec: %+v", ps)
	}
	ps2 := ParsePreviewSpec("left:30%")
	if ps2.Pos != PreviewLeft || ps2.Percent != 30 || ps2.Hidden {
		t.Fatalf("unexpected PreviewSpec: %+v", ps2)
	}
}

func TestWriteANSILineTruncation(t *testing.T) {
	var b strings.Builder
	raw := []byte("\x1b[32mhello\x1b[0m world")
	used := writeANSILine(&b, raw, 8, false)
	if used != 8 {
		t.Fatalf("expected 8 cells written, got %d", used)
	}
	got := b.String()
	if got != "\x1b[32mhello\x1b[0m wo" {
		t.Fatalf("unexpected ANSI truncated output: %q", got)
	}
}

func TestAppEditAndMultiSelect(t *testing.T) {
	st := store.New(false)
	st.Append([]byte("alpha.go"))
	st.Append([]byte("beta.go"))
	st.Append([]byte("gamma.go"))
	st.MarkDone()

	eng := NewTestEngine()
	app := New(Config{Multi: true, Layout: LayoutReverse}, st, eng)
	app.termW = 80
	app.termH = 24
	app.viewH = 24

	// Populate search results
	pat := matcher.ParsePattern("", matcher.CaseSmart, false, matcher.SchemePath)
	app.result = eng.Search(st.Snapshot(), pat)

	// Toggle first item, move down, toggle second item
	app.toggleCurrentMulti()
	app.moveSelection(1)
	app.toggleCurrentMulti()

	res := app.acceptSelection()
	if res.Status != ExitAccepted || len(res.Selected) != 2 {
		t.Fatalf("expected 2 selected items, got %+v", res)
	}
	if res.Selected[0] != "alpha.go" || res.Selected[1] != "beta.go" {
		t.Fatalf("unexpected selection order: %v", res.Selected)
	}
}

func NewTestEngine() *matcher.Engine {
	return matcher.NewEngine(2, false, false)
}
