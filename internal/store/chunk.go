package store

import (
	"bytes"
	"sync"
	"sync/atomic"
)

const (
	// ChunkCapacity is the number of items stored per chunk.
	// 512 keeps lock contention low during ingestion while providing fine-grained
	// parallelism for matcher workers.
	ChunkCapacity = 512

	// InitialChunkBufCap is the initial byte slab size per chunk.
	InitialChunkBufCap = 32 * 1024

	// FlagHasANSI indicates the raw item contains ANSI escape sequences.
	FlagHasANSI uint16 = 1 << 0
	// FlagNonASCII indicates the plain item contains non-ASCII UTF-8 bytes.
	FlagNonASCII uint16 = 1 << 1
)

// ItemMeta stores compact metadata for a single item inside a Chunk.
// It contains zero pointers so Go's GC does not scan per-item entries.
type ItemMeta struct {
	RawOff    uint32 // offset in Chunk.rawBuf
	RawLen    uint32 // byte length in Chunk.rawBuf
	PlainOff  uint32 // offset in Chunk.plainBuf (or rawBuf if !FlagHasANSI)
	PlainLen  uint32 // byte length of searchable plain text
	OrigIdx   uint32 // 0-based global insertion index
	BaseOff   uint16 // byte offset of basename inside plain text (clamped to 65535)
	Flags     uint16 // bitmask of Flag*
}

// Chunk holds up to ChunkCapacity items backed by contiguous byte slabs.
// Once a chunk reaches ChunkCapacity or is sealed by a Snapshot, it is completely
// immutable and can be read concurrently without any synchronization.
type Chunk struct {
	rawBuf   []byte
	plainBuf []byte
	items    []ItemMeta
	sealed   bool
}

func newChunk() *Chunk {
	return &Chunk{
		rawBuf:   make([]byte, 0, InitialChunkBufCap),
		plainBuf: nil, // allocated lazily only when ANSI stripping is used
		items:    make([]ItemMeta, 0, ChunkCapacity),
	}
}

// Len returns the number of items in the chunk.
func (c *Chunk) Len() int {
	return len(c.items)
}

// Meta returns the ItemMeta at index idx within the chunk.
func (c *Chunk) Meta(idx int) ItemMeta {
	return c.items[idx]
}

// PlainBytes returns the searchable plain-text bytes for item idx.
// Callers must not mutate the returned slice.
func (c *Chunk) PlainBytes(idx int) []byte {
	m := c.items[idx]
	if m.Flags&FlagHasANSI != 0 {
		return c.plainBuf[m.PlainOff : m.PlainOff+m.PlainLen]
	}
	return c.rawBuf[m.RawOff : m.RawOff+m.RawLen]
}

// RawBytes returns the original display bytes (possibly containing ANSI codes).
// Callers must not mutate the returned slice.
func (c *Chunk) RawBytes(idx int) []byte {
	m := c.items[idx]
	return c.rawBuf[m.RawOff : m.RawOff+m.RawLen]
}

// Snapshot represents an immutable view of a Store at a point in time.
type Snapshot struct {
	Chunks []*Chunk
	Total  int
}

// ItemRef uniquely identifies an item in a Store.
type ItemRef struct {
	ChunkIdx uint32
	ItemIdx  uint32
}

// Store is a thread-safe, append-only chunked item store optimized for
// concurrent high-throughput ingestion and lock-free parallel matching.
type Store struct {
	mu       sync.Mutex
	chunks   []*Chunk
	total    atomic.Int64
	done     atomic.Bool
	stripANS bool
}

// New creates a new Store. If stripANSI is true, ANSI escape sequences are
// stripped into a separate searchable buffer while preserving raw bytes for display.
func New(stripANSI bool) *Store {
	return &Store{
		chunks:   make([]*Chunk, 0, 64),
		stripANS: stripANSI,
	}
}

// Append adds a single item to the store. Safe for concurrent callers.
func (s *Store) Append(raw []byte) {
	s.mu.Lock()
	s.appendLocked(raw)
	s.mu.Unlock()
}

// AppendBatch adds multiple items under a single lock acquisition for high throughput.
func (s *Store) AppendBatch(items [][]byte) {
	if len(items) == 0 {
		return
	}
	s.mu.Lock()
	for _, raw := range items {
		s.appendLocked(raw)
	}
	s.mu.Unlock()
}

func (s *Store) appendLocked(raw []byte) {
	var c *Chunk
	if n := len(s.chunks); n == 0 || s.chunks[n-1].sealed || len(s.chunks[n-1].items) >= ChunkCapacity {
		c = newChunk()
		s.chunks = append(s.chunks, c)
	} else {
		c = s.chunks[n-1]
	}

	rawOff := uint32(len(c.rawBuf))
	c.rawBuf = append(c.rawBuf, raw...)
	rawLen := uint32(len(raw))

	var flags uint16
	var plainOff, plainLen uint32
	var plainSlice []byte

	if s.stripANS && bytes.IndexByte(raw, 0x1b) >= 0 {
		flags |= FlagHasANSI
		plainOff = uint32(len(c.plainBuf))
		c.plainBuf = appendStripANSI(c.plainBuf, raw)
		plainLen = uint32(len(c.plainBuf)) - plainOff
		plainSlice = c.plainBuf[plainOff : plainOff+plainLen]
	} else {
		plainOff = rawOff
		plainLen = rawLen
		plainSlice = c.rawBuf[rawOff : rawOff+rawLen]
	}

	// Detect non-ASCII and compute basename offset in one pass.
	baseOff := 0
	nonASCII := false
	for i := 0; i < len(plainSlice); i++ {
		b := plainSlice[i]
		if b >= 0x80 {
			nonASCII = true
		} else if b == '/' || b == '\\' {
			if i+1 < len(plainSlice) {
				baseOff = i + 1
			}
		}
	}
	if nonASCII {
		flags |= FlagNonASCII
	}
	if baseOff > 65535 {
		baseOff = 65535
	}

	origIdx := uint32(s.total.Load())
	c.items = append(c.items, ItemMeta{
		RawOff:   rawOff,
		RawLen:   rawLen,
		PlainOff: plainOff,
		PlainLen: plainLen,
		OrigIdx:  origIdx,
		BaseOff:  uint16(baseOff),
		Flags:    flags,
	})
	s.total.Add(1)
}

// MarkDone signals that no further items will be appended.
func (s *Store) MarkDone() {
	s.done.Store(true)
}

// IsDone reports whether ingestion has completed.
func (s *Store) IsDone() bool {
	return s.done.Load()
}

// Total returns the current number of items in the store.
func (s *Store) Total() int {
	return int(s.total.Load())
}

// Snapshot captures a consistent, immutable view of all items currently stored.
// Sealing the tail chunk guarantees that all chunks in the snapshot are never
// mutated again, making parallel reads completely lock-free and race-free.
func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	n := len(s.chunks)
	if n == 0 {
		s.mu.Unlock()
		return Snapshot{}
	}
	s.chunks[n-1].sealed = true
	chunks := make([]*Chunk, n)
	copy(chunks, s.chunks)
	total := int(s.total.Load())
	s.mu.Unlock()

	return Snapshot{
		Chunks: chunks,
		Total:  total,
	}
}

// ChunkLen returns the number of valid items in chunk index ci of the snapshot.
func (snap Snapshot) ChunkLen(ci int) int {
	return len(snap.Chunks[ci].items)
}

// PlainBytes returns the plain searchable bytes for an ItemRef.
func (snap Snapshot) PlainBytes(ref ItemRef) []byte {
	return snap.Chunks[ref.ChunkIdx].PlainBytes(int(ref.ItemIdx))
}

// RawBytes returns the raw display bytes for an ItemRef.
func (snap Snapshot) RawBytes(ref ItemRef) []byte {
	return snap.Chunks[ref.ChunkIdx].RawBytes(int(ref.ItemIdx))
}

// Meta returns the ItemMeta for an ItemRef.
func (snap Snapshot) Meta(ref ItemRef) ItemMeta {
	return snap.Chunks[ref.ChunkIdx].Meta(int(ref.ItemIdx))
}

// appendStripANSI strips ANSI CSI/OSC/2-byte escape sequences from src into dst.
func appendStripANSI(dst, src []byte) []byte {
	n := len(src)
	i := 0
	for i < n {
		if src[i] != 0x1b {
			dst = append(dst, src[i])
			i++
			continue
		}
		// ESC sequence
		i++
		if i >= n {
			break
		}
		switch src[i] {
		case '[': // CSI: ESC [ params intermediates final(0x40-0x7E)
			i++
			for i < n && (src[i] < 0x40 || src[i] > 0x7e) {
				i++
			}
			if i < n {
				i++
			}
		case ']': // OSC: ESC ] ... (BEL or ST)
			i++
			for i < n {
				if src[i] == 0x07 {
					i++
					break
				}
				if src[i] == 0x1b && i+1 < n && src[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		case '(', ')', '*', '+': // Charset designation (3 bytes total)
			i += 2
		default:
			// 2-byte escape
			i++
		}
	}
	return dst
}
