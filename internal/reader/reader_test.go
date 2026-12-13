package reader

import (
	"context"
	"strings"
	"testing"

	"github.com/n8patty/ff/internal/store"
)

func TestReadStreamNewlineAndCRLF(t *testing.T) {
	input := "one\ntwo\r\nthree\nfour"
	st := store.New(false)
	err := ReadStream(context.Background(), strings.NewReader(input), Options{Delim: '\n'}, st, nil)
	if err != nil {
		t.Fatalf("ReadStream failed: %v", err)
	}
	if !st.IsDone() {
		t.Fatalf("expected store to be marked done")
	}
	if st.Total() != 4 {
		t.Fatalf("expected 4 items, got %d", st.Total())
	}
	snap := st.Snapshot()
	want := []string{"one", "two", "three", "four"}
	for i, w := range want {
		got := string(snap.PlainBytes(store.ItemRef{ChunkIdx: 0, ItemIdx: uint32(i)}))
		if got != w {
			t.Fatalf("item %d: got %q, want %q", i, got, w)
		}
	}
}

func TestReadStreamNulDelim(t *testing.T) {
	input := "a/b c\x00d/e\nf\x00"
	st := store.New(false)
	err := ReadStream(context.Background(), strings.NewReader(input), Options{Delim: 0}, st, nil)
	if err != nil {
		t.Fatalf("ReadStream failed: %v", err)
	}
	if st.Total() != 2 {
		t.Fatalf("expected 2 items, got %d", st.Total())
	}
	snap := st.Snapshot()
	if got := string(snap.PlainBytes(store.ItemRef{ChunkIdx: 0, ItemIdx: 1})); got != "d/e\nf" {
		t.Fatalf("unexpected item 1: %q", got)
	}
}
