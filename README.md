# ff

A high-performance `fzf` / `fff` clone written in pure Go with **zero external dependencies** (standard library only) and full **Go 1.22** compatibility.

## Features

- **Zero external modules**: compiles with Go 1.22+ using only the Go standard library (no `golang.org/x/*`, no CGo).
- **Unix filter & built-in fast file finder**:
  - Reads streaming stdin when piped (`git ls-files | ff`, `ps aux | ff`).
  - Automatically runs a parallel filesystem walker respecting hierarchical `.gitignore` rules (and skipping `.git`) when stdin is a TTY or a directory is passed (`ff`, `ff ./src`).
- **High-performance fuzzy matching engine**:
  - SIMD-accelerated (`bytes.IndexByte`) subsequence prefilter rejecting non-matches in ~20 ns with zero allocations.
  - Smith-Waterman (fzf V2 style) scoring with word-boundary, camelCase, path-separator, consecutive-run, and basename bonuses (`--scheme=path`).
  - Separate 1D scoring pass (L1-cache friendly, no traceback matrix during bulk search) + exact DP traceback only for visible rows.
  - Slab-allocated chunk store (`512` items/chunk, pointer-free item metadata) minimizing GC pause overhead.
  - Incremental narrowing cache when extending queries + lock-free atomic chunk scheduling across CPU cores + O(N) 11-bit LSD radix sort on packed 64-bit sort keys.
- **Full extended search syntax**:
  - `foo bar` (AND), `foo | bar` (OR), `'foo` (exact), `^foo` (prefix), `foo$` (suffix), `^foo$` (whole-line exact), `!foo` (inverse), smart-case by default (`-i` ignore, `+i` respect).
- **Interactive zero-dependency TUI**:
  - Direct `/dev/tty` raw termios (`ioctl`), synchronized output (`DEC 2026`), fullscreen or inline `--height` mode, `--reverse` layout, multi-select (`-m`), ANSI input support (`--ansi`), mouse wheel & click/double-click support, bracketed paste, and async debounced preview pane (`--preview`, `--preview-window`) with process-group cancellation.

## Install / Build

```bash
go install github.com/n8patty/ff/cmd/ff@latest
```

Or build from source:

```bash
go build -o ff ./cmd/ff
```

Cross-compiles cleanly on Linux, macOS, and BSD with Go 1.22+:

```bash
go test -race ./...
go test -bench=. -benchmem ./internal/matcher
```

## Usage

```bash
# Built-in parallel file finder (respects .gitignore, path-aware scoring)
ff
ff ./src --reverse --preview 'head -n 60 {}'

# Inline height mode (preserves terminal scrollback)
ff --height 40% --reverse

# Unix pipeline filter
git log --oneline | ff --no-sort --ansi

# Multi-select files and open in editor
ff -m --preview 'cat {}' | xargs -r $EDITOR

# Non-interactive filter mode
ff -f "main !test"
```

## Keybindings

| Key | Action |
| --- | --- |
| `Up` / `Down`, `Ctrl-P` / `Ctrl-N`, `Ctrl-K` / `Ctrl-J` | Move selection |
| `PgUp` / `PgDn`, Mouse Wheel | Page / scroll list (or preview pane when hovering) |
| `Tab` / `Shift-Tab` | Toggle multi-select (`-m`) |
| `Enter` / Double-Click | Accept selection |
| `Esc` / `Ctrl-C` / `Ctrl-G` | Cancel (exit code 130) |
| `Alt-Up` / `Alt-Down` / `Shift-Up` / `Shift-Down` | Scroll preview pane |
| `Ctrl-/` | Toggle preview pane visibility |
| `Ctrl-A` / `Ctrl-E`, `Alt-B` / `Alt-F`, `Ctrl-W` / `Ctrl-U` | Readline prompt editing |

## Benchmarks

Measured on a 4-core Intel N150 (`go test -bench=. -benchmem ./internal/matcher`):

| Benchmark | Time | Allocations |
| --- | --- | --- |
| `BenchmarkFuzzyMatchASCIINoMatch` | `~19 ns/op` | `0 B/op, 0 allocs/op` |
| `BenchmarkFuzzyMatchASCIIZeroAlloc` | `~1.9 µs/op` | `0 B/op, 0 allocs/op` |
| `BenchmarkEngineSearch100k` (100k file paths, parallel match + sort) | `~3.9 ms/op` | `34 allocs/op` |
| `BenchmarkRadixSort100k` (100k results) | `~3.5 ms/op` | `1 alloc/op` |

## Architecture

- [`cmd/ff/main.go`](cmd/ff/main.go): CLI parser, filter mode, and interactive orchestration.
- [`internal/store`](internal/store/chunk.go): Append-only slab/chunk storage with zero-pointer item headers and immutable snapshots.
- [`internal/matcher`](internal/matcher/fuzzy.go): SIMD prefilter, Smith-Waterman DP (ASCII + Unicode), extended query parser, parallel search engine, incremental narrowing cache, and LSD radix sort.
- [`internal/walker`](internal/walker/walker.go): Parallel directory walker using unsorted `ReadDir` with hierarchical `.gitignore` matching.
- [`internal/reader`](internal/reader/reader.go): Large-buffer streaming stdin reader (`\n` or NUL-delimited).
- [`internal/term`](internal/term/term.go): Pure stdlib raw termios, `SIGWINCH`, ANSI/SGR mouse/UTF-8 input decoder, and Unicode display width calculation.
- [`internal/preview`](internal/preview/preview.go): Debounced async preview runner with process-group cleanup.
- [`internal/ui`](internal/ui/ui.go): Synchronized single-write TUI renderer with fullscreen/inline modes, match highlighting, multi-select, and preview pane.
