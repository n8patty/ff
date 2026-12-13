package store

import (
	"fmt"
	"sync"
	"testing"
)

func TestStoreAppendAndSnapshot(t *testing.T) {
	st := New(true)
	st.Append([]byte("src/internal/main.go"))
	st.Append([]byte("\x1b[32mhello/world.txt\x1b[0m"))
	st.Append([]byte("café/résumé.md"))

	if st.Total() != 3 {
		t.Fatalf("expected total 3, got %d", st.Total())
	}

	snap := st.Snapshot()
	if snap.Total != 3 {
		t.Fatalf("expected snapshot total 3, got %d", snap.Total)
	}

	// Item 0: plain ASCII path
	ref0 := ItemRef{ChunkIdx: 0, ItemIdx: 0}
	if got := string(snap.PlainBytes(ref0)); got != "src/internal/main.go" {
		t.Fatalf("unexpected item 0: %q", got)
	}
	m0 := snap.Meta(ref0)
	if m0.BaseOff != 13 {
		t.Fatalf("expected BaseOff=13 for main.go, got %d", m0.BaseOff)
	}
	if m0.Flags != 0 {
		t.Fatalf("expected Flags=0, got %d", m0.Flags)
	}

	// Item 1: ANSI stripped in plain, preserved in raw
	ref1 := ItemRef{ChunkIdx: 0, ItemIdx: 1}
	if got := string(snap.PlainBytes(ref1)); got != "hello/world.txt" {
		t.Fatalf("expected stripped plain text, got %q", got)
	}
	if got := string(snap.RawBytes(ref1)); got != "\x1b[32mhello/world.txt\x1b[0m" {
		t.Fatalf("expected raw ANSI preserved, got %q", got)
	}
	m1 := snap.Meta(ref1)
	if m1.Flags&FlagHasANSI == 0 {
		t.Fatalf("expected FlagHasANSI set")
	}
	if m1.BaseOff != 6 {
		t.Fatalf("expected BaseOff=6, got %d", m1.BaseOff)
	}

	// Item 2: non-ASCII detection
	ref2 := ItemRef{ChunkIdx: 0, ItemIdx: 2}
	if snap.Meta(ref2).Flags&FlagNonASCII == 0 {
		t.Fatalf("expected FlagNonASCII set")
	}
}

func TestStoreConcurrentAppendAndSnapshot(t *testing.T) {
	st := New(false)
	const writers = 4
	const perWriter = 2000

	var wg sync.WaitGroup
	wg.Add(writers + 2)

	for w := 0; w < writers; w++ {
		wID := w
		go func() {
			defer wg.Done()
			batch := make([][]byte, 0, 32)
			for i := 0; i < perWriter; i++ {
				batch = append(batch, []byte(fmt.Sprintf("dir%d/sub/file_%04d.go", wID, i)))
				if len(batch) == 32 {
					st.AppendBatch(batch)
					batch = batch[:0]
				}
			}
			st.AppendBatch(batch)
		}()
	}

	// Concurrent snapshot readers while writers are hammering the store
	for r := 0; r < 2; r++ {
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				snap := st.Snapshot()
				count := 0
				for ci, ch := range snap.Chunks {
					n := ch.Len()
					for ii := 0; ii < n; ii++ {
						_ = snap.PlainBytes(ItemRef{ChunkIdx: uint32(ci), ItemIdx: uint32(ii)})
						count++
					}
				}
				if count != snap.Total {
					t.Errorf("snapshot count mismatch: iterated %d vs snap.Total %d", count, snap.Total)
					return
				}
			}
		}()
	}

	wg.Wait()
	if st.Total() != writers*perWriter {
		t.Fatalf("expected %d total items, got %d", writers*perWriter, st.Total())
	}
}
