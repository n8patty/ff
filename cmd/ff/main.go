package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/n8patty/ff/internal/matcher"
	"github.com/n8patty/ff/internal/reader"
	"github.com/n8patty/ff/internal/store"
	"github.com/n8patty/ff/internal/term"
	"github.com/n8patty/ff/internal/ui"
	"github.com/n8patty/ff/internal/walker"
)

const version = "0.1.0"

type cliOptions struct {
	query         string
	filter        string
	hasFilter     bool
	multi         bool
	caseMode      matcher.CaseMode
	exact         bool
	scheme        matcher.Scheme
	schemeSet     bool
	layout        ui.Layout
	heightLines   int
	heightPercent int
	prompt        string
	header        string
	previewCmd    string
	previewSpec   ui.PreviewSpec
	noSort        bool
	tac           bool
	select1       bool
	exit0         bool
	ansi          bool
	read0         bool
	print0        bool
	hidden        bool
	noIgnore      bool
	includeDirs   bool
	maxDepth      int
	dir           string
	noMouse       bool
	workers       int
	showHelp      bool
	showVersion   bool
}

func main() {
	opts, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "ff: %v\nTry 'ff --help' for more information.\n", err)
		os.Exit(2)
	}

	if opts.showHelp {
		printHelp()
		return
	}
	if opts.showVersion {
		fmt.Printf("ff %s\n", version)
		return
	}

	stdinIsTTY := term.IsTerminal(int(os.Stdin.Fd()))

	// Auto-select path scheme when walking files unless explicitly overridden
	if !opts.schemeSet {
		if stdinIsTTY || opts.dir != "" {
			opts.scheme = matcher.SchemePath
		} else {
			opts.scheme = matcher.SchemeDefault
		}
	}

	st := store.New(opts.ansi)
	engine := matcher.NewEngine(opts.workers, opts.noSort, opts.tac)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Non-interactive filter mode (-f / --filter)
	if opts.hasFilter {
		if stdinIsTTY || opts.dir != "" {
			walker.Walk(ctx, walker.Options{
				Root:        opts.dir,
				Hidden:      opts.hidden,
				NoIgnore:    opts.noIgnore,
				MaxDepth:    opts.maxDepth,
				IncludeDirs: opts.includeDirs,
			}, st, nil)
		} else {
			delim := byte('\n')
			if opts.read0 {
				delim = 0
			}
			if err := reader.ReadStream(ctx, os.Stdin, reader.Options{Delim: delim}, st, nil); err != nil {
				fmt.Fprintf(os.Stderr, "ff: read error: %v\n", err)
				os.Exit(2)
			}
		}

		snap := st.Snapshot()
		pat := matcher.ParsePattern(opts.filter, opts.caseMode, opts.exact, opts.scheme)
		res := engine.Search(snap, pat)
		if len(res.Matches) == 0 {
			os.Exit(1)
		}
		outDelim := byte('\n')
		if opts.print0 {
			outDelim = 0
		}
		bw := bufio.NewWriterSize(os.Stdout, 64*1024)
		for _, mr := range res.Matches {
			_, _ = bw.Write(snap.PlainBytes(mr.Ref()))
			_ = bw.WriteByte(outDelim)
		}
		_ = bw.Flush()
		return
	}

	// Interactive TUI mode
	app := ui.New(ui.Config{
		InitialQuery:  opts.query,
		Prompt:        opts.prompt,
		Header:        opts.header,
		Layout:        opts.layout,
		Multi:         opts.multi,
		CaseMode:      opts.caseMode,
		Exact:         opts.exact,
		Scheme:        opts.scheme,
		ANSI:          opts.ansi,
		Select1:       opts.select1,
		Exit0:         opts.exit0,
		HeightLines:   opts.heightLines,
		HeightPercent: opts.heightPercent,
		PreviewCmd:    opts.previewCmd,
		PreviewSpec:   opts.previewSpec,
		NoMouse:       opts.noMouse,
	}, st, engine)

	// Start async ingestion (parallel file walker if stdin is TTY or --dir given, else stdin stream)
	go func() {
		if stdinIsTTY || opts.dir != "" {
			walker.Walk(ctx, walker.Options{
				Root:        opts.dir,
				Hidden:      opts.hidden,
				NoIgnore:    opts.noIgnore,
				MaxDepth:    opts.maxDepth,
				IncludeDirs: opts.includeDirs,
			}, st, app.NotifyProgress)
		} else {
			delim := byte('\n')
			if opts.read0 {
				delim = 0
			}
			_ = reader.ReadStream(ctx, os.Stdin, reader.Options{Delim: delim}, st, app.NotifyProgress)
		}
	}()

	res, err := app.Run()
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ff: terminal error: %v\n", err)
		os.Exit(2)
	}

	if res.Status == ui.ExitAccepted && len(res.Selected) > 0 {
		outDelim := "\n"
		if opts.print0 {
			outDelim = "\x00"
		}
		bw := bufio.NewWriter(os.Stdout)
		for _, item := range res.Selected {
			_, _ = bw.WriteString(item)
			_, _ = bw.WriteString(outDelim)
		}
		_ = bw.Flush()
	}

	os.Exit(int(res.Status))
}

func parseArgs(args []string) (cliOptions, error) {
	opts := cliOptions{
		prompt:      "> ",
		previewSpec: ui.ParsePreviewSpec("right:50%"),
	}

	nextVal := func(i *int, flagName string) (string, error) {
		if *i+1 >= len(args) {
			return "", fmt.Errorf("option %s requires an argument", flagName)
		}
		*i++
		return args[*i], nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]

		// Handle --flag=value syntax
		flagName := arg
		hasEq := false
		eqVal := ""
		if strings.HasPrefix(arg, "--") {
			if eq := strings.IndexByte(arg, '='); eq >= 0 {
				flagName = arg[:eq]
				eqVal = arg[eq+1:]
				hasEq = true
			}
		}

		getVal := func() (string, error) {
			if hasEq {
				return eqVal, nil
			}
			return nextVal(&i, flagName)
		}

		switch flagName {
		case "-h", "--help":
			opts.showHelp = true
		case "--version":
			opts.showVersion = true
		case "-q", "--query":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.query = v
		case "-f", "--filter":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.filter = v
			opts.hasFilter = true
		case "-m", "--multi":
			opts.multi = true
		case "-i":
			opts.caseMode = matcher.CaseIgnore
		case "+i":
			opts.caseMode = matcher.CaseRespect
		case "-e", "--exact":
			opts.exact = true
		case "--reverse":
			opts.layout = ui.LayoutReverse
		case "--layout":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			switch strings.ToLower(v) {
			case "default":
				opts.layout = ui.LayoutDefault
			case "reverse":
				opts.layout = ui.LayoutReverse
			default:
				return opts, fmt.Errorf("invalid layout %q (expected default or reverse)", v)
			}
		case "--scheme":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			switch strings.ToLower(v) {
			case "default":
				opts.scheme = matcher.SchemeDefault
				opts.schemeSet = true
			case "path":
				opts.scheme = matcher.SchemePath
				opts.schemeSet = true
			default:
				return opts, fmt.Errorf("invalid scheme %q (expected default or path)", v)
			}
		case "--height":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			v = strings.TrimPrefix(v, "~")
			if strings.HasSuffix(v, "%") {
				n, err := strconv.Atoi(strings.TrimSuffix(v, "%"))
				if err != nil || n < 1 || n > 100 {
					return opts, fmt.Errorf("invalid height percentage %q", v)
				}
				opts.heightPercent = n
				opts.heightLines = 0
			} else {
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					return opts, fmt.Errorf("invalid height %q", v)
				}
				opts.heightLines = n
				opts.heightPercent = 0
			}
		case "--prompt":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.prompt = v
		case "--header":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.header = v
		case "--preview":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.previewCmd = v
		case "--preview-window":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.previewSpec = ui.ParsePreviewSpec(v)
		case "--no-sort", "+s":
			opts.noSort = true
		case "--tac":
			opts.tac = true
		case "-1", "--select-1":
			opts.select1 = true
		case "-0", "--exit-0":
			opts.exit0 = true
		case "--ansi":
			opts.ansi = true
		case "--read0":
			opts.read0 = true
		case "--print0":
			opts.print0 = true
		case "-H", "--hidden":
			opts.hidden = true
		case "--no-ignore":
			opts.noIgnore = true
		case "--dirs":
			opts.includeDirs = true
		case "--max-depth":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return opts, fmt.Errorf("invalid max-depth %q", v)
			}
			opts.maxDepth = n
		case "--dir":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			opts.dir = v
		case "--no-mouse":
			opts.noMouse = true
		case "--workers":
			v, err := getVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return opts, fmt.Errorf("invalid workers %q", v)
			}
			opts.workers = n
		default:
			// Allow a bare positional directory path when stdin is a TTY (fff-style: `ff ./src`)
			if !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+") && opts.dir == "" {
				opts.dir = arg
				continue
			}
			return opts, fmt.Errorf("unknown option %q", arg)
		}
	}

	return opts, nil
}

func printHelp() {
	fmt.Print(`ff - high-performance zero-dependency fuzzy finder (fzf/fff clone)

USAGE:
  ff [OPTIONS] [DIR]
  <command> | ff [OPTIONS]

SEARCH OPTIONS:
  -q, --query STR          Start with the given query
  -f, --filter STR         Non-interactive filter mode (print matches and exit)
  -e, --exact              Enable exact-match by default
  -i                       Case-insensitive match (default: smart-case)
  +i                       Case-sensitive match
      --scheme NAME        Scoring scheme: default, path (auto: path for files)
      --no-sort, +s        Do not sort results
      --tac                Reverse order of input

INTERFACE OPTIONS:
  -m, --multi              Enable multi-select with Tab / Shift-Tab
      --reverse            Alias for --layout=reverse (prompt at top)
      --layout NAME        Layout: default (bottom-up), reverse (top-down)
      --height N|N%        Display inline below cursor instead of fullscreen
      --prompt STR         Input prompt string (default: "> ")
      --header STR         Sticky header line
      --preview CMD        Preview command ({} item, {+} selected, {q} query, {n} index)
      --preview-window S   Preview layout: right|left|up|down[:N%][:hidden]
      --ansi               Enable ANSI color code parsing in input
      --no-mouse           Disable mouse support

SCRIPTING / IO OPTIONS:
  -1, --select-1           Automatically select when there is only 1 match
  -0, --exit-0             Exit immediately with code 1 when there are 0 matches
      --read0              Read NUL-delimited input records
      --print0             Print NUL-delimited output records

FILE FINDER OPTIONS (when stdin is a TTY or DIR is specified):
  -H, --hidden             Include hidden dotfiles and directories
      --no-ignore          Do not respect .gitignore rules or skip .git
      --dirs               Include directories in results
      --max-depth N        Maximum directory traversal depth
      --dir PATH           Root directory to search (default: ".")
      --workers N          Number of matcher worker goroutines

EXTENDED SEARCH SYNTAX:
  foo bar                  Match foo AND bar
  foo | bar                Match foo OR bar
  'foo                     Exact substring match
  ^foo                     Prefix match
  foo$                     Suffix match
  ^foo$                    Exact whole-line match
  !foo                     Inverse match (exclude foo)

KEYBINDINGS:
  Up/Down, Ctrl-P/N/J/K    Move selection
  PgUp/PgDn, Mouse Wheel   Scroll list (or preview pane when hovering)
  Tab / Shift-Tab          Toggle multi-select (-m)
  Enter / Double-Click     Accept selection
  Esc / Ctrl-C / Ctrl-G    Cancel
  Alt-Up / Alt-Down        Scroll preview window
  Ctrl-/                   Toggle preview window visibility
  Ctrl-A/E/W/U, Alt-B/F    Readline prompt editing
`)
}
