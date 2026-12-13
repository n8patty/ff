package matcher

import (
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/n8patty/ff/internal/store"
)

// MatchResult represents a single matched item and its packed sort key.
// Size is 16 bytes with zero pointers (GC-free).
type MatchResult struct {
	SortKey  uint64 // lower SortKey sorts first: (invScore << 44) | (clampedLen << 30) | origIdx
	ChunkIdx uint32
	ItemIdx  uint32
}

// Ref returns the store.ItemRef for this match.
func (r MatchResult) Ref() store.ItemRef {
	return store.ItemRef{ChunkIdx: r.ChunkIdx, ItemIdx: r.ItemIdx}
}

const (
	scoreBias = 1 << 19 // supports scores in [-524288, +524287]
	maxScore  = (1 << 20) - 1
	maxLenKey = (1 << 14) - 1
	maxIdxKey = (1 << 30) - 1
)

// makeSortKey packs (score DESC, plainLen ASC, origIdx ASC) into a single uint64
// so sorting can compare one register instead of multiple fields.
func makeSortKey(score int, plainLen uint32, origIdx uint32, tac bool) uint64 {
	s := score + scoreBias
	if s < 0 {
		s = 0
	} else if s > maxScore {
		s = maxScore
	}
	invScore := uint64(maxScore - s)

	l := uint64(plainLen)
	if l > maxLenKey {
		l = maxLenKey
	}

	idx := uint64(origIdx)
	if idx > maxIdxKey {
		idx = maxIdxKey
	}
	if tac {
		idx = maxIdxKey - idx
	}

	return (invScore << 44) | (l << 30) | idx
}

// SearchResult holds the sorted matches for a given query snapshot.
type SearchResult struct {
	Query      string
	Pattern    *Pattern
	Snapshot   store.Snapshot
	Matches    []MatchResult
	TotalItems int
	Cancelled  bool
}

// Engine executes parallel, cancellable fuzzy searches over a store.Store.
type Engine struct {
	workers int
	noSort  bool
	tac     bool

	// Reusable per-worker slabs
	slabs []*Slab

	// Incremental narrowing cache protected by cacheMu
	cacheMu     sync.Mutex
	lastPattern *Pattern
	lastSnapCnt int // number of chunks already scanned in lastMatches
	lastTailLen int // items in last chunk of previous snapshot
	lastMatches []MatchResult

	// Generation counter for instant cancellation of superseded searches
	gen atomic.Uint64
}

// NewEngine creates a parallel matching engine.
// If workers <= 0, runtime.GOMAXPROCS(0) is used.
func NewEngine(workers int, noSort, tac bool) *Engine {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if workers < 1 {
		workers = 1
	}
	slabs := make([]*Slab, workers)
	for i := 0; i < workers; i++ {
		slabs[i] = NewSlab()
	}
	return &Engine{
		workers: workers,
		noSort:  noSort,
		tac:     tac,
		slabs:   slabs,
	}
}

// Cancel aborts any currently running search.
func (e *Engine) Cancel() {
	e.gen.Add(1)
}

// Search runs pattern against snap across all workers.
// If another Search or Cancel is invoked concurrently, this search exits early
// with Cancelled = true.
func (e *Engine) Search(snap store.Snapshot, pat *Pattern) SearchResult {
	myGen := e.gen.Add(1)

	res := SearchResult{
		Query:      pat.Raw,
		Pattern:    pat,
		Snapshot:   snap,
		TotalItems: snap.Total,
	}

	if snap.Total == 0 {
		e.updateCache(pat, snap, nil)
		return res
	}

	// Empty query fast path: no matching needed, just emit all items in order (or tac order).
	if pat.IsEmpty() {
		matches := make([]MatchResult, 0, snap.Total)
		if !e.tac {
			for ci, ch := range snap.Chunks {
				n := ch.Len()
				for ii := 0; ii < n; ii++ {
					matches = append(matches, MatchResult{
						ChunkIdx: uint32(ci),
						ItemIdx:  uint32(ii),
					})
				}
			}
		} else {
			for ci := len(snap.Chunks) - 1; ci >= 0; ci-- {
				ch := snap.Chunks[ci]
				for ii := ch.Len() - 1; ii >= 0; ii-- {
					matches = append(matches, MatchResult{
						ChunkIdx: uint32(ci),
						ItemIdx:  uint32(ii),
					})
				}
			}
		}
		res.Matches = matches
		e.updateCache(pat, snap, nil)
		return res
	}

	// Check if we can incrementally narrow from the previous query's matches.
	var cachedPrev []MatchResult
	var cachedChunks int
	e.cacheMu.Lock()
	if len(e.lastMatches) > 0 &&
		e.lastSnapCnt > 0 &&
		e.lastSnapCnt <= len(snap.Chunks) &&
		e.lastTailLen == snap.Chunks[e.lastSnapCnt-1].Len() &&
		pat.CanNarrowFrom(e.lastPattern) {
		cachedPrev = e.lastMatches
		cachedChunks = e.lastSnapCnt
	}
	e.cacheMu.Unlock()

	var matches []MatchResult
	var cancelled bool

	if cachedPrev != nil {
		matches, cancelled = e.searchIncremental(snap, pat, cachedPrev, cachedChunks, myGen)
	} else {
		matches, cancelled = e.searchFull(snap, pat, myGen)
	}

	if cancelled {
		res.Cancelled = true
		return res
	}

	if !e.noSort && len(matches) > 1 {
		sortMatches(matches)
	} else if e.noSort && len(matches) > 1 {
		// Restore deterministic chunk/item order across parallel workers
		slices.SortFunc(matches, func(a, b MatchResult) int {
			if a.ChunkIdx != b.ChunkIdx {
				if e.tac {
					if a.ChunkIdx > b.ChunkIdx {
						return -1
					}
					return 1
				}
				if a.ChunkIdx < b.ChunkIdx {
					return -1
				}
				return 1
			}
			if e.tac {
				if a.ItemIdx > b.ItemIdx {
					return -1
				}
				if a.ItemIdx < b.ItemIdx {
					return 1
				}
				return 0
			}
			if a.ItemIdx < b.ItemIdx {
				return -1
			}
			if a.ItemIdx > b.ItemIdx {
				return 1
			}
			return 0
		})
	}

	e.updateCache(pat, snap, matches)
	res.Matches = matches
	return res
}

func (e *Engine) updateCache(pat *Pattern, snap store.Snapshot, matches []MatchResult) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	if pat.IsEmpty() || len(snap.Chunks) == 0 {
		e.lastPattern = nil
		e.lastMatches = nil
		e.lastSnapCnt = 0
		e.lastTailLen = 0
		return
	}
	e.lastPattern = pat
	e.lastMatches = matches
	e.lastSnapCnt = len(snap.Chunks)
	e.lastTailLen = snap.Chunks[len(snap.Chunks)-1].Len()
}

func (e *Engine) searchFull(snap store.Snapshot, pat *Pattern, myGen uint64) ([]MatchResult, bool) {
	numChunks := len(snap.Chunks)
	workers := e.workers
	if numChunks < workers {
		workers = numChunks
	}

	// Single-worker fast path for small corpora (avoids goroutine scheduling overhead)
	if workers == 1 || snap.Total < 1024 {
		slab := e.slabs[0]
		out := make([]MatchResult, 0, 256)
		for ci := 0; ci < numChunks; ci++ {
			if e.gen.Load() != myGen {
				return nil, true
			}
			ch := snap.Chunks[ci]
			n := ch.Len()
			for ii := 0; ii < n; ii++ {
				meta := ch.Meta(ii)
				plain := ch.PlainBytes(ii)
				nonASCII := meta.Flags&store.FlagNonASCII != 0
				if sc, ok, _ := pat.Match(plain, nonASCII, int(meta.BaseOff), false, slab, nil); ok {
					out = append(out, MatchResult{
						SortKey:  makeSortKey(sc, meta.PlainLen, meta.OrigIdx, e.tac),
						ChunkIdx: uint32(ci),
						ItemIdx:  uint32(ii),
					})
				}
			}
		}
		return out, false
	}

	var nextChunk atomic.Int64
	var cancelled atomic.Bool
	partials := make([][]MatchResult, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		wIdx := w
		go func() {
			defer wg.Done()
			slab := e.slabs[wIdx]
			local := make([]MatchResult, 0, 256)
			for {
				if e.gen.Load() != myGen {
					cancelled.Store(true)
					return
				}
				ci := int(nextChunk.Add(1) - 1)
				if ci >= numChunks {
					break
				}
				ch := snap.Chunks[ci]
				n := ch.Len()
				for ii := 0; ii < n; ii++ {
					meta := ch.Meta(ii)
					plain := ch.PlainBytes(ii)
					nonASCII := meta.Flags&store.FlagNonASCII != 0
					if sc, ok, _ := pat.Match(plain, nonASCII, int(meta.BaseOff), false, slab, nil); ok {
						local = append(local, MatchResult{
							SortKey:  makeSortKey(sc, meta.PlainLen, meta.OrigIdx, e.tac),
							ChunkIdx: uint32(ci),
							ItemIdx:  uint32(ii),
						})
					}
				}
			}
			partials[wIdx] = local
		}()
	}
	wg.Wait()

	if cancelled.Load() || e.gen.Load() != myGen {
		return nil, true
	}

	total := 0
	for _, p := range partials {
		total += len(p)
	}
	merged := make([]MatchResult, 0, total)
	for _, p := range partials {
		merged = append(merged, p...)
	}
	return merged, false
}

func (e *Engine) searchIncremental(
	snap store.Snapshot,
	pat *Pattern,
	prev []MatchResult,
	prevChunks int,
	myGen uint64,
) ([]MatchResult, bool) {
	newChunks := len(snap.Chunks) - prevChunks
	totalWork := len(prev) + newChunks*store.ChunkCapacity

	// Small incremental set: single-threaded is fastest
	if totalWork < 2048 || e.workers == 1 {
		slab := e.slabs[0]
		out := make([]MatchResult, 0, len(prev)/2+16)
		for i, mr := range prev {
			if i&511 == 0 && e.gen.Load() != myGen {
				return nil, true
			}
			ch := snap.Chunks[mr.ChunkIdx]
			meta := ch.Meta(int(mr.ItemIdx))
			plain := ch.PlainBytes(int(mr.ItemIdx))
			nonASCII := meta.Flags&store.FlagNonASCII != 0
			if sc, ok, _ := pat.Match(plain, nonASCII, int(meta.BaseOff), false, slab, nil); ok {
				out = append(out, MatchResult{
					SortKey:  makeSortKey(sc, meta.PlainLen, meta.OrigIdx, e.tac),
					ChunkIdx: mr.ChunkIdx,
					ItemIdx:  mr.ItemIdx,
				})
			}
		}
		for ci := prevChunks; ci < len(snap.Chunks); ci++ {
			if e.gen.Load() != myGen {
				return nil, true
			}
			ch := snap.Chunks[ci]
			n := ch.Len()
			for ii := 0; ii < n; ii++ {
				meta := ch.Meta(ii)
				plain := ch.PlainBytes(ii)
				nonASCII := meta.Flags&store.FlagNonASCII != 0
				if sc, ok, _ := pat.Match(plain, nonASCII, int(meta.BaseOff), false, slab, nil); ok {
					out = append(out, MatchResult{
						SortKey:  makeSortKey(sc, meta.PlainLen, meta.OrigIdx, e.tac),
						ChunkIdx: uint32(ci),
						ItemIdx:  uint32(ii),
					})
				}
			}
		}
		return out, false
	}

	// Parallel incremental narrowing over prev + newly arrived chunks
	workers := e.workers
	partials := make([][]MatchResult, workers)
	var cancelled atomic.Bool
	var nextChunk atomic.Int64
	nextChunk.Store(int64(prevChunks))

	slicePerWorker := (len(prev) + workers - 1) / workers

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		wIdx := w
		start := w * slicePerWorker
		end := start + slicePerWorker
		if end > len(prev) {
			end = len(prev)
		}
		go func() {
			defer wg.Done()
			slab := e.slabs[wIdx]
			local := make([]MatchResult, 0, 128)
			if start < end {
				for i := start; i < end; i++ {
					if i&511 == 0 && e.gen.Load() != myGen {
						cancelled.Store(true)
						return
					}
					mr := prev[i]
					ch := snap.Chunks[mr.ChunkIdx]
					meta := ch.Meta(int(mr.ItemIdx))
					plain := ch.PlainBytes(int(mr.ItemIdx))
					nonASCII := meta.Flags&store.FlagNonASCII != 0
					if sc, ok, _ := pat.Match(plain, nonASCII, int(meta.BaseOff), false, slab, nil); ok {
						local = append(local, MatchResult{
							SortKey:  makeSortKey(sc, meta.PlainLen, meta.OrigIdx, e.tac),
							ChunkIdx: mr.ChunkIdx,
							ItemIdx:  mr.ItemIdx,
						})
					}
				}
			}
			for {
				if e.gen.Load() != myGen {
					cancelled.Store(true)
					return
				}
				ci := int(nextChunk.Add(1) - 1)
				if ci >= len(snap.Chunks) {
					break
				}
				ch := snap.Chunks[ci]
				n := ch.Len()
				for ii := 0; ii < n; ii++ {
					meta := ch.Meta(ii)
					plain := ch.PlainBytes(ii)
					nonASCII := meta.Flags&store.FlagNonASCII != 0
					if sc, ok, _ := pat.Match(plain, nonASCII, int(meta.BaseOff), false, slab, nil); ok {
						local = append(local, MatchResult{
							SortKey:  makeSortKey(sc, meta.PlainLen, meta.OrigIdx, e.tac),
							ChunkIdx: uint32(ci),
							ItemIdx:  uint32(ii),
						})
					}
				}
			}
			partials[wIdx] = local
		}()
	}
	wg.Wait()

	if cancelled.Load() || e.gen.Load() != myGen {
		return nil, true
	}

	total := 0
	for _, p := range partials {
		total += len(p)
	}
	merged := make([]MatchResult, 0, total)
	for _, p := range partials {
		merged = append(merged, p...)
	}
	return merged, false
}

// sortMatches sorts MatchResult by SortKey ascending.
// Uses pdqsort for small slices and 8-bit/11-bit LSD radix sort for large slices
// (O(N) linear time on 64-bit SortKeys — dramatically faster than O(N log N) for 50k+ matches!).
func sortMatches(matches []MatchResult) {
	n := len(matches)
	if n < 2048 {
		slices.SortFunc(matches, func(a, b MatchResult) int {
			if a.SortKey < b.SortKey {
				return -1
			}
			if a.SortKey > b.SortKey {
				return 1
			}
			return 0
		})
		return
	}

	// 4-pass 16-bit? 65536 buckets = 512KB (fits in L2), or 6-pass 11-bit (2048 buckets = 16KB, fits in L1!).
	// Let's use 11-bit radix passes (2048 buckets = 16KB on stack) and skip passes where all keys share the same digit!
	const (
		bits    = 11
		buckets = 1 << bits
		mask    = buckets - 1
	)
	aux := make([]MatchResult, n)
	src := matches
	dst := aux

	// Compute exact bitmask of bits that vary across keys so invariant radix passes are skipped in O(1).
	var varying uint64
	firstKey := src[0].SortKey
	for i := 1; i < n; i++ {
		varying |= src[i].SortKey ^ firstKey
	}
	if varying == 0 {
		return
	}

	swapped := false
	for shift := uint(0); shift < 64; shift += bits {
		if (varying>>shift)&mask == 0 {
			continue
		}
		var counts [buckets]int
		for i := 0; i < n; i++ {
			counts[(src[i].SortKey>>shift)&mask]++
		}
		sum := 0
		for b := 0; b < buckets; b++ {
			c := counts[b]
			counts[b] = sum
			sum += c
		}
		for i := 0; i < n; i++ {
			k := (src[i].SortKey >> shift) & mask
			dst[counts[k]] = src[i]
			counts[k]++
		}
		src, dst = dst, src
		swapped = !swapped
	}

	if swapped {
		copy(matches, src)
	}
}
