package matcher

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/n8patty/ff/internal/store"
)

func TestFuzzyScoreConsistencyAndPositions(t *testing.T) {
	slab := NewSlab()
	cases := []struct {
		text    string
		pattern string
		scheme  Scheme
		baseOff int
	}{
		{"src/internal/matcher/fuzzy.go", "fzy", SchemePath, 21},
		{"src/internal/matcher/fuzzy.go", "imf", SchemePath, 21},
		{"src/internal/matcher/fuzzy.go", "m", SchemePath, 21},
		{"FooBarBazQux", "fbb", SchemeDefault, 0},
		{"aaaaaaaaabbbbbbbb", "ab", SchemeDefault, 0},
		{"a/b/c/a/b/c/abc.go", "abc", SchemePath, 12},
		{"cmd/ff/main.go", "main", SchemePath, 7},
		{"café/résumé_matcher.go", "résm", SchemePath, 5},
		{"日本語/ファイル検索.go", "検索", SchemePath, 10},
	}

	for _, tc := range cases {
		pat := ParsePattern(tc.pattern, CaseSmart, false, tc.scheme)
		nonASCII := false
		for i := 0; i < len(tc.text); i++ {
			if tc.text[i] >= 0x80 {
				nonASCII = true
				break
			}
		}

		scoreFast, okFast, _ := pat.Match([]byte(tc.text), nonASCII, tc.baseOff, false, slab, nil)
		scorePos, okPos, pos := pat.Match([]byte(tc.text), nonASCII, tc.baseOff, true, slab, nil)

		if !okFast || !okPos {
			t.Fatalf("expected match for %q against %q", tc.pattern, tc.text)
		}
		if scoreFast != scorePos {
			t.Fatalf("score mismatch for %q in %q: fast=%d vs traceback=%d", tc.pattern, tc.text, scoreFast, scorePos)
		}
		if len(pos) != len([]rune(tc.pattern)) {
			t.Fatalf("expected %d positions for %q in %q, got %v", len([]rune(tc.pattern)), tc.pattern, tc.text, pos)
		}
		for i := 1; i < len(pos); i++ {
			if pos[i] <= pos[i-1] {
				t.Fatalf("positions not strictly increasing: %v", pos)
			}
		}
	}
}

func TestFuzzyRankingQuality(t *testing.T) {
	st := store.New(false)
	items := []string{
		"internal/very/deep/main/something/other.go",
		"cmd/ff/main.go",
		"main_archive_backup_old.go",
		"m/a/i/n/file.txt",
		"src/domain/maintain.go",
	}
	for _, it := range items {
		st.Append([]byte(it))
	}
	st.MarkDone()

	eng := NewEngine(4, false, false)
	pat := ParsePattern("main.go", CaseSmart, false, SchemePath)
	res := eng.Search(st.Snapshot(), pat)

	if len(res.Matches) == 0 {
		t.Fatalf("expected matches")
	}
	top := string(res.Snapshot.PlainBytes(res.Matches[0].Ref()))
	if top != "cmd/ff/main.go" {
		t.Fatalf("expected cmd/ff/main.go to rank #1, got %q", top)
	}
}

func TestExtendedSearchSyntax(t *testing.T) {
	st := store.New(false)
	items := []string{
		"alpha_one.go",
		"alpha_two.rs",
		"beta_one.go",
		"gamma_test.go",
		"AlphaUpper.go",
	}
	for _, it := range items {
		st.Append([]byte(it))
	}
	st.MarkDone()

	eng := NewEngine(2, false, false)
	snap := st.Snapshot()

	tests := []struct {
		query   string
		want    []string
		mode    CaseMode
		exact   bool
	}{
		{"^alpha .go$", []string{"alpha_one.go", "AlphaUpper.go"}, CaseSmart, false},
		{"^alpha .go$ !Upper", []string{"alpha_one.go"}, CaseSmart, false},
		{"one | two", []string{"alpha_one.go", "alpha_two.rs", "beta_one.go"}, CaseSmart, false},
		{"'test.go", []string{"gamma_test.go"}, CaseSmart, false},
		{"^beta_one.go$", []string{"beta_one.go"}, CaseSmart, false},
		{"Alpha", []string{"AlphaUpper.go"}, CaseSmart, false}, // smart-case respects uppercase
		{"Alpha", []string{"alpha_one.go", "alpha_two.rs", "AlphaUpper.go"}, CaseIgnore, false},
	}

	for _, tc := range tests {
		pat := ParsePattern(tc.query, tc.mode, tc.exact, SchemeDefault)
		res := eng.Search(snap, pat)
		got := make([]string, len(res.Matches))
		for i, mr := range res.Matches {
			got[i] = string(snap.PlainBytes(mr.Ref()))
		}
		slices.Sort(got)
		want := slices.Clone(tc.want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("query %q: got %v, want %v", tc.query, got, want)
		}
	}
}

func TestIncrementalNarrowingMatchesFullSearch(t *testing.T) {
	st := store.New(false)
	rng := rand.New(rand.NewSource(42))
	dirs := []string{"cmd", "internal", "pkg", "src", "api", "core", "utils", "web"}
	files := []string{"main.go", "matcher.go", "engine.go", "walker.go", "server.go", "handler.go", "config.go", "index.ts"}
	for i := 0; i < 5000; i++ {
		p := fmt.Sprintf("%s/%s/%s_%d/%s",
			dirs[rng.Intn(len(dirs))],
			dirs[rng.Intn(len(dirs))],
			dirs[rng.Intn(len(dirs))],
			i,
			files[rng.Intn(len(files))],
		)
		st.Append([]byte(p))
	}
	st.MarkDone()
	snap := st.Snapshot()

	engInc := NewEngine(4, false, false)
	engFull := NewEngine(4, false, false)

	queries := []string{"m", "ma", "mat", "match", "matchg", "matchgo"}
	for _, q := range queries {
		pat := ParsePattern(q, CaseSmart, false, SchemePath)
		resInc := engInc.Search(snap, pat)

		// Fresh engine with empty cache does full scan
		engFull.lastPattern = nil
		engFull.lastMatches = nil
		resFull := engFull.Search(snap, pat)

		if len(resInc.Matches) != len(resFull.Matches) {
			t.Fatalf("query %q: incremental count %d != full count %d", q, len(resInc.Matches), len(resFull.Matches))
		}
		for i := range resInc.Matches {
			if resInc.Matches[i] != resFull.Matches[i] {
				t.Fatalf("query %q: mismatch at index %d: inc=%+v full=%+v", q, i, resInc.Matches[i], resFull.Matches[i])
			}
		}
	}
}

func TestRadixSortEquivalence(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	const n = 25000
	a := make([]MatchResult, n)
	for i := 0; i < n; i++ {
		a[i] = MatchResult{
			SortKey:  makeSortKey(rng.Intn(5000)-500, uint32(rng.Intn(400)), uint32(i), false),
			ChunkIdx: uint32(i / 512),
			ItemIdx:  uint32(i % 512),
		}
	}
	b := slices.Clone(a)

	sortMatches(a)
	slices.SortFunc(b, func(x, y MatchResult) int {
		if x.SortKey < y.SortKey {
			return -1
		}
		if x.SortKey > y.SortKey {
			return 1
		}
		return 0
	})

	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			t.Fatalf("radix sort diverged at %d: got %+v want %+v", i, a[i], b[i])
		}
	}
}

func BenchmarkFuzzyMatchASCIIZeroAlloc(b *testing.B) {
	slab := NewSlab()
	text := []byte("internal/services/authentication/oauth2/token_validator_test.go")
	pat := []byte("authtokval")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, ok, _ := FuzzyMatchASCII(text, pat, false, SchemePath, 40, false, slab, nil)
		if !ok {
			b.Fatal("expected match")
		}
	}
}

func BenchmarkFuzzyMatchASCIINoMatch(b *testing.B) {
	slab := NewSlab()
	text := []byte("internal/services/authentication/oauth2/token_validator_test.go")
	pat := []byte("zzzzq")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, ok, _ := FuzzyMatchASCII(text, pat, false, SchemePath, 40, false, slab, nil)
		if ok {
			b.Fatal("expected no match")
		}
	}
}

func buildBenchStore(n int) *store.Store {
	st := store.New(false)
	rng := rand.New(rand.NewSource(12345))
	segments := []string{
		"cmd", "internal", "pkg", "services", "controllers", "models", "middleware",
		"database", "migrations", "frontend", "components", "hooks", "utils", "scripts",
	}
	names := []string{
		"main.go", "server.go", "router.go", "auth_handler.go", "fuzzy_matcher.go",
		"chunk_store.go", "file_walker.go", "config_loader.go", "metrics.go", "README.md",
	}
	batch := make([][]byte, 0, 256)
	for i := 0; i < n; i++ {
		depth := 2 + rng.Intn(4)
		var sb strings.Builder
		for d := 0; d < depth; d++ {
			sb.WriteString(segments[rng.Intn(len(segments))])
			sb.WriteByte('/')
		}
		sb.WriteString(names[rng.Intn(len(names))])
		batch = append(batch, []byte(sb.String()))
		if len(batch) == 256 {
			st.AppendBatch(batch)
			batch = batch[:0]
		}
	}
	st.AppendBatch(batch)
	st.MarkDone()
	return st
}

func BenchmarkEngineSearch100k(b *testing.B) {
	st := buildBenchStore(100_000)
	snap := st.Snapshot()
	eng := NewEngine(0, false, false)
	pat := ParsePattern("fuzzmat", CaseSmart, false, SchemePath)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng.lastPattern = nil
		eng.lastMatches = nil
		res := eng.Search(snap, pat)
		if len(res.Matches) == 0 {
			b.Fatal("expected matches")
		}
	}
}

func BenchmarkRadixSort100k(b *testing.B) {
	rng := rand.New(rand.NewSource(7))
	base := make([]MatchResult, 100_000)
	for i := range base {
		base[i] = MatchResult{
			SortKey:  makeSortKey(rng.Intn(2000), uint32(rng.Intn(200)), uint32(i), false),
			ChunkIdx: uint32(i / 512),
			ItemIdx:  uint32(i % 512),
		}
	}
	buf := make([]MatchResult, len(base))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(buf, base)
		sortMatches(buf)
	}
}
