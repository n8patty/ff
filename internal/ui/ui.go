package ui

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/n8patty/ff/internal/matcher"
	"github.com/n8patty/ff/internal/preview"
	"github.com/n8patty/ff/internal/store"
	"github.com/n8patty/ff/internal/term"
)

// Layout controls prompt and list ordering.
type Layout uint8

const (
	LayoutDefault Layout = iota // prompt at bottom, best match at bottom
	LayoutReverse               // prompt at top, best match at top
)

// PreviewPos controls where the preview pane is placed.
type PreviewPos uint8

const (
	PreviewRight PreviewPos = iota
	PreviewLeft
	PreviewDown
	PreviewUp
)

// PreviewSpec configures the preview pane geometry and initial visibility.
type PreviewSpec struct {
	Pos     PreviewPos
	Percent int  // 1..90
	Hidden  bool // start hidden (toggle with Ctrl-/)
}

// ParsePreviewSpec parses strings like "right:50%", "down:40%", "up:30%:hidden", "hidden".
func ParsePreviewSpec(spec string) PreviewSpec {
	ps := PreviewSpec{
		Pos:     PreviewRight,
		Percent: 50,
	}
	if spec == "" {
		return ps
	}
	for _, part := range strings.Split(spec, ":") {
		part = strings.TrimSpace(strings.ToLower(part))
		switch part {
		case "right":
			ps.Pos = PreviewRight
		case "left":
			ps.Pos = PreviewLeft
		case "down", "bottom":
			ps.Pos = PreviewDown
		case "up", "top":
			ps.Pos = PreviewUp
		case "hidden":
			ps.Hidden = true
		default:
			if strings.HasSuffix(part, "%") {
				if n, err := strconv.Atoi(strings.TrimSuffix(part, "%")); err == nil && n >= 10 && n <= 90 {
					ps.Percent = n
				}
			}
		}
	}
	return ps
}

// Config configures the interactive TUI.
type Config struct {
	InitialQuery  string
	Prompt        string
	Header        string
	Layout        Layout
	Multi         bool
	CaseMode      matcher.CaseMode
	Exact         bool
	Scheme        matcher.Scheme
	ANSI          bool
	Select1       bool
	Exit0         bool
	HeightLines   int // >0 for fixed inline lines
	HeightPercent int // >0 for percentage inline height
	PreviewCmd    string
	PreviewSpec   PreviewSpec
	NoMouse       bool
}

// ExitStatus indicates how the TUI terminated.
type ExitStatus int

const (
	ExitAccepted ExitStatus = 0
	ExitNoMatch  ExitStatus = 1
	ExitAborted  ExitStatus = 130
)

// RunResult is returned when the TUI exits.
type RunResult struct {
	Status   ExitStatus
	Selected []string
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// App manages interactive TUI state, input handling, async search, and rendering.
type App struct {
	cfg    Config
	st     *store.Store
	engine *matcher.Engine
	tty    *term.TTY

	// Terminal dimensions
	termW int
	termH int
	viewH int // actual UI height (== termH in fullscreen, <= termH in inline mode)

	// Inline cursor management
	inlineMode    bool
	inlineDrawnH  int

	// Input buffer (runes for UTF-8 editing)
	query  []rune
	cursor int

	// Current search results
	result       matcher.SearchResult
	selIdx       int // selected index within result.Matches
	scrollOffset int // first visible index in result.Matches

	// Multi-select tracking (keyed by store.ItemRef in selection order)
	selectedOrder []store.ItemRef
	selectedSet   map[store.ItemRef]struct{}

	// Preview state
	previewRunner  *preview.Runner
	previewVisible bool
	previewLines   []string
	previewErr     string
	previewScroll  int
	lastPreviewRef store.ItemRef
	hasPreviewRef  bool

	// Mouse double-click tracking
	lastClickTime time.Time
	lastClickIdx  int

	// Async channels
	progressCh      chan struct{}
	searchTriggerCh chan string
	searchDoneCh    chan matcher.SearchResult
	previewDoneCh   chan preview.Result

	// Render scratch buffers
	frameBuf  bytes.Buffer
	uiSlab    *matcher.Slab
	posScratch []int
	spinnerIdx int
	searchBusy bool
}

// New creates a new TUI App.
func New(cfg Config, st *store.Store, engine *matcher.Engine) *App {
	if cfg.Prompt == "" {
		cfg.Prompt = "> "
	}
	qRunes := []rune(cfg.InitialQuery)
	app := &App{
		cfg:             cfg,
		st:              st,
		engine:          engine,
		query:           qRunes,
		cursor:          len(qRunes),
		selectedSet:     make(map[store.ItemRef]struct{}),
		previewVisible:  cfg.PreviewCmd != "" && !cfg.PreviewSpec.Hidden,
		progressCh:      make(chan struct{}, 1),
		searchTriggerCh: make(chan string, 1),
		searchDoneCh:    make(chan matcher.SearchResult, 4),
		previewDoneCh:   make(chan preview.Result, 4),
		uiSlab:          matcher.NewSlab(),
		posScratch:      make([]int, 0, 64),
		inlineMode:      cfg.HeightLines > 0 || cfg.HeightPercent > 0,
		lastClickIdx:    -1,
	}
	if cfg.PreviewCmd != "" {
		app.previewRunner = preview.NewRunner(cfg.PreviewCmd, func(res preview.Result) {
			select {
			case app.previewDoneCh <- res:
			default:
				// Drain stale preview and replace
				select {
				case <-app.previewDoneCh:
				default:
				}
				select {
				case app.previewDoneCh <- res:
				default:
				}
			}
		})
	}
	return app
}

// NotifyProgress signals the UI that new items have arrived in the store.
// Non-blocking and safe to call from walker/reader goroutines.
func (a *App) NotifyProgress() {
	select {
	case a.progressCh <- struct{}{}:
	default:
	}
}

// Run starts the interactive TUI loop and blocks until the user accepts or cancels.
func (a *App) Run() (RunResult, error) {
	altScreen := !a.inlineMode
	tty, err := term.Open(altScreen, !a.cfg.NoMouse)
	if err != nil {
		return RunResult{Status: ExitAborted}, err
	}
	a.tty = tty
	defer func() {
		if a.previewRunner != nil {
			a.previewRunner.Close()
		}
		if a.inlineMode && a.inlineDrawnH > 0 {
			a.clearInlineArea()
		}
		tty.Close()
	}()

	a.termW, a.termH = tty.Size()
	a.computeViewHeight()

	// Start background search worker
	stopSearch := make(chan struct{})
	defer close(stopSearch)
	go a.searchLoop(stopSearch)

	// Trigger initial search
	a.triggerSearch()
	a.render()

	// Periodic ticker for spinner & throttled streaming updates
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	dirtyProgress := false
	initialAutoCheckDone := false

	for {
		select {
		case ev, ok := <-tty.Events():
			if !ok {
				return RunResult{Status: ExitAborted}, nil
			}
			if done, res := a.handleEvent(ev); done {
				return res, nil
			}
			a.render()

		case <-a.progressCh:
			dirtyProgress = true

		case <-ticker.C:
			needRender := false
			if !a.st.IsDone() {
				a.spinnerIdx = (a.spinnerIdx + 1) % len(spinnerFrames)
				needRender = true
			}
			if dirtyProgress {
				dirtyProgress = false
				a.triggerSearch()
			}
			if needRender {
				a.render()
			}

		case res := <-a.searchDoneCh:
			if res.Cancelled {
				continue
			}
			// Ignore results for an older query if user already typed ahead
			if res.Query != string(a.query) {
				continue
			}
			a.searchBusy = false
			a.result = res
			a.clampSelection()
			a.requestPreviewIfChanged()

			// Check --select-1 / --exit-0 once ingestion finishes
			if !initialAutoCheckDone && a.st.IsDone() && res.TotalItems == a.st.Total() {
				initialAutoCheckDone = true
				if a.cfg.Exit0 && len(res.Matches) == 0 {
					return RunResult{Status: ExitNoMatch}, nil
				}
				if a.cfg.Select1 && len(res.Matches) == 1 {
					item := string(res.Snapshot.PlainBytes(res.Matches[0].Ref()))
					return RunResult{Status: ExitAccepted, Selected: []string{item}}, nil
				}
			}
			a.render()

		case pres := <-a.previewDoneCh:
			a.previewLines = pres.Lines
			a.previewErr = pres.Err
			a.previewScroll = 0
			a.render()
		}
	}
}

func (a *App) searchLoop(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case q := <-a.searchTriggerCh:
			// Drain to latest queued query
			for {
				select {
				case nextQ := <-a.searchTriggerCh:
					q = nextQ
				default:
					goto runSearch
				}
			}
		runSearch:
			snap := a.st.Snapshot()
			pat := matcher.ParsePattern(q, a.cfg.CaseMode, a.cfg.Exact, a.cfg.Scheme)
			res := a.engine.Search(snap, pat)
			if !res.Cancelled {
				select {
				case a.searchDoneCh <- res:
				case <-stop:
					return
				}
			}
		}
	}
}

func (a *App) triggerSearch() {
	a.searchBusy = true
	a.engine.Cancel()
	q := string(a.query)
	select {
	case a.searchTriggerCh <- q:
	default:
		select {
		case <-a.searchTriggerCh:
		default:
		}
		select {
		case a.searchTriggerCh <- q:
		default:
		}
	}
}

func (a *App) computeViewHeight() {
	if !a.inlineMode {
		a.viewH = a.termH
		return
	}
	h := a.cfg.HeightLines
	if a.cfg.HeightPercent > 0 {
		h = (a.termH * a.cfg.HeightPercent) / 100
	}
	if h < 4 {
		h = 4
	}
	if h > a.termH {
		h = a.termH
	}
	a.viewH = h
}

func (a *App) handleEvent(ev term.Event) (bool, RunResult) {
	switch ev.Key {
	case term.KeyResize:
		a.termW = ev.Width
		a.termH = ev.Height
		a.computeViewHeight()
		a.clampSelection()
		return false, RunResult{}

	case term.KeyEsc, term.KeyCtrlC, term.KeyCtrlG, term.KeyCtrlQ:
		return true, RunResult{Status: ExitAborted}

	case term.KeyEnter:
		return true, a.acceptSelection()

	// Navigation
	case term.KeyUp, term.KeyCtrlP, term.KeyCtrlK:
		if a.cfg.Layout == LayoutReverse {
			a.moveSelection(-1)
		} else {
			a.moveSelection(1)
		}
	case term.KeyDown, term.KeyCtrlN, term.KeyCtrlJ:
		if a.cfg.Layout == LayoutReverse {
			a.moveSelection(1)
		} else {
			a.moveSelection(-1)
		}
	case term.KeyPgUp:
		page := a.listHeight()
		if page < 1 {
			page = 1
		}
		if a.cfg.Layout == LayoutReverse {
			a.moveSelection(-page)
		} else {
			a.moveSelection(page)
		}
	case term.KeyPgDn:
		page := a.listHeight()
		if page < 1 {
			page = 1
		}
		if a.cfg.Layout == LayoutReverse {
			a.moveSelection(page)
		} else {
			a.moveSelection(-page)
		}
	case term.KeyMouseScrollUp:
		if a.isMouseInPreview(ev.MouseX, ev.MouseY) {
			a.scrollPreview(-3)
		} else if a.cfg.Layout == LayoutReverse {
			a.moveSelection(-3)
		} else {
			a.moveSelection(3)
		}
	case term.KeyMouseScrollDown:
		if a.isMouseInPreview(ev.MouseX, ev.MouseY) {
			a.scrollPreview(3)
		} else if a.cfg.Layout == LayoutReverse {
			a.moveSelection(3)
		} else {
			a.moveSelection(-3)
		}
	case term.KeyMouseClick:
		if done, res := a.handleMouseClick(ev.MouseX, ev.MouseY); done {
			return true, res
		}

	// Preview controls
	case term.KeyShiftUp, term.KeyAltUp:
		a.scrollPreview(-1)
	case term.KeyShiftDown, term.KeyAltDown:
		a.scrollPreview(1)
	case term.KeyCtrlSlash:
		if a.cfg.PreviewCmd != "" {
			a.previewVisible = !a.previewVisible
			if a.previewVisible {
				a.hasPreviewRef = false
				a.requestPreviewIfChanged()
			}
		}

	// Multi-select toggle
	case term.KeyTab:
		if a.cfg.Multi {
			a.toggleCurrentMulti()
			a.moveSelection(1)
		}
	case term.KeyShiftTab:
		if a.cfg.Multi {
			a.toggleCurrentMulti()
			a.moveSelection(-1)
		}

	// Query editing
	case term.KeyRune:
		a.insertRune(ev.Rune)
		a.triggerSearch()
	case term.KeyBackspace, term.KeyCtrlH:
		if a.cursor > 0 {
			a.query = append(a.query[:a.cursor-1], a.query[a.cursor:]...)
			a.cursor--
			a.triggerSearch()
		}
	case term.KeyDelete, term.KeyCtrlD:
		if a.cursor < len(a.query) {
			a.query = append(a.query[:a.cursor], a.query[a.cursor+1:]...)
			a.triggerSearch()
		} else if ev.Key == term.KeyCtrlD && len(a.query) == 0 {
			return true, RunResult{Status: ExitAborted}
		}
	case term.KeyCtrlW, term.KeyAltBackspace:
		a.deleteWordBackward()
		a.triggerSearch()
	case term.KeyAltD:
		a.deleteWordForward()
		a.triggerSearch()
	case term.KeyCtrlU:
		if a.cursor > 0 {
			a.query = a.query[a.cursor:]
			a.cursor = 0
			a.triggerSearch()
		}
	case term.KeyLeft, term.KeyCtrlB:
		if a.cursor > 0 {
			a.cursor--
		}
	case term.KeyRight, term.KeyCtrlF:
		if a.cursor < len(a.query) {
			a.cursor++
		}
	case term.KeyHome, term.KeyCtrlA:
		a.cursor = 0
	case term.KeyEnd, term.KeyCtrlE:
		a.cursor = len(a.query)
	case term.KeyAltB, term.KeyAltLeft, term.KeyCtrlLeft:
		a.moveWordBackward()
	case term.KeyAltF, term.KeyAltRight, term.KeyCtrlRight:
		a.moveWordForward()
	case term.KeyCtrlL:
		// Force full redraw (handled after handleEvent)
	}

	return false, RunResult{}
}

func (a *App) insertRune(r rune) {
	a.query = append(a.query, 0)
	copy(a.query[a.cursor+1:], a.query[a.cursor:])
	a.query[a.cursor] = r
	a.cursor++
}

func (a *App) deleteWordBackward() {
	if a.cursor == 0 {
		return
	}
	i := a.cursor
	for i > 0 && a.query[i-1] == ' ' {
		i--
	}
	for i > 0 && a.query[i-1] != ' ' && a.query[i-1] != '/' {
		i--
	}
	a.query = append(a.query[:i], a.query[a.cursor:]...)
	a.cursor = i
}

func (a *App) deleteWordForward() {
	if a.cursor >= len(a.query) {
		return
	}
	i := a.cursor
	for i < len(a.query) && a.query[i] == ' ' {
		i++
	}
	for i < len(a.query) && a.query[i] != ' ' && a.query[i] != '/' {
		i++
	}
	a.query = append(a.query[:a.cursor], a.query[i:]...)
}

func (a *App) moveWordBackward() {
	i := a.cursor
	for i > 0 && a.query[i-1] == ' ' {
		i--
	}
	for i > 0 && a.query[i-1] != ' ' && a.query[i-1] != '/' {
		i--
	}
	a.cursor = i
}

func (a *App) moveWordForward() {
	i := a.cursor
	for i < len(a.query) && a.query[i] == ' ' {
		i++
	}
	for i < len(a.query) && a.query[i] != ' ' && a.query[i] != '/' {
		i++
	}
	a.cursor = i
}

func (a *App) moveSelection(delta int) {
	n := len(a.result.Matches)
	if n == 0 {
		a.selIdx = 0
		a.scrollOffset = 0
		return
	}
	a.selIdx += delta
	if a.selIdx < 0 {
		a.selIdx = 0
	}
	if a.selIdx >= n {
		a.selIdx = n - 1
	}
	a.clampSelection()
	a.requestPreviewIfChanged()
}

func (a *App) clampSelection() {
	n := len(a.result.Matches)
	if n == 0 {
		a.selIdx = 0
		a.scrollOffset = 0
		return
	}
	if a.selIdx < 0 {
		a.selIdx = 0
	}
	if a.selIdx >= n {
		a.selIdx = n - 1
	}
	lh := a.listHeight()
	if lh < 1 {
		lh = 1
	}
	if a.selIdx < a.scrollOffset {
		a.scrollOffset = a.selIdx
	} else if a.selIdx >= a.scrollOffset+lh {
		a.scrollOffset = a.selIdx - lh + 1
	}
	maxOffset := n - lh
	if maxOffset < 0 {
		maxOffset = 0
	}
	if a.scrollOffset > maxOffset {
		a.scrollOffset = maxOffset
	}
	if a.scrollOffset < 0 {
		a.scrollOffset = 0
	}
}

func (a *App) toggleCurrentMulti() {
	if len(a.result.Matches) == 0 || a.selIdx >= len(a.result.Matches) {
		return
	}
	ref := a.result.Matches[a.selIdx].Ref()
	if _, exists := a.selectedSet[ref]; exists {
		delete(a.selectedSet, ref)
		for i, r := range a.selectedOrder {
			if r == ref {
				a.selectedOrder = append(a.selectedOrder[:i], a.selectedOrder[i+1:]...)
				break
			}
		}
	} else {
		a.selectedSet[ref] = struct{}{}
		a.selectedOrder = append(a.selectedOrder, ref)
	}
}

func (a *App) acceptSelection() RunResult {
	if len(a.selectedOrder) > 0 {
		snap := a.st.Snapshot()
		out := make([]string, 0, len(a.selectedOrder))
		for _, ref := range a.selectedOrder {
			if int(ref.ChunkIdx) < len(snap.Chunks) && int(ref.ItemIdx) < snap.Chunks[ref.ChunkIdx].Len() {
				out = append(out, string(snap.PlainBytes(ref)))
			}
		}
		return RunResult{Status: ExitAccepted, Selected: out}
	}
	if len(a.result.Matches) == 0 || a.selIdx >= len(a.result.Matches) {
		return RunResult{Status: ExitNoMatch}
	}
	ref := a.result.Matches[a.selIdx].Ref()
	item := string(a.result.Snapshot.PlainBytes(ref))
	return RunResult{Status: ExitAccepted, Selected: []string{item}}
}

func (a *App) scrollPreview(delta int) {
	if !a.previewVisible {
		return
	}
	a.previewScroll += delta
	if a.previewScroll < 0 {
		a.previewScroll = 0
	}
	maxScroll := len(a.previewLines) - 1
	if maxScroll < 0 {
		maxScroll = 0
	}
	if a.previewScroll > maxScroll {
		a.previewScroll = maxScroll
	}
}

func (a *App) requestPreviewIfChanged() {
	if a.previewRunner == nil || !a.previewVisible {
		return
	}
	if len(a.result.Matches) == 0 || a.selIdx >= len(a.result.Matches) {
		if a.hasPreviewRef {
			a.hasPreviewRef = false
			a.previewLines = nil
			a.previewErr = ""
			a.previewRunner.Request("", nil, 0, string(a.query))
		}
		return
	}
	ref := a.result.Matches[a.selIdx].Ref()
	if a.hasPreviewRef && ref == a.lastPreviewRef {
		return
	}
	a.hasPreviewRef = true
	a.lastPreviewRef = ref

	item := string(a.result.Snapshot.PlainBytes(ref))
	var selStrings []string
	if len(a.selectedOrder) > 0 {
		snap := a.st.Snapshot()
		selStrings = make([]string, 0, len(a.selectedOrder))
		for _, sref := range a.selectedOrder {
			if int(sref.ChunkIdx) < len(snap.Chunks) && int(sref.ItemIdx) < snap.Chunks[sref.ChunkIdx].Len() {
				selStrings = append(selStrings, string(snap.PlainBytes(sref)))
			}
		}
	}
	a.previewRunner.Request(item, selStrings, int(a.result.Snapshot.Meta(ref).OrigIdx), string(a.query))
}

type rect struct {
	x, y, w, h int
}

func (a *App) computeLayout() (mainRect rect, prevRect rect, hasPreview bool) {
	w, h := a.termW, a.viewH
	if w < 10 {
		w = 10
	}
	if h < 3 {
		h = 3
	}

	if !a.previewVisible || a.cfg.PreviewCmd == "" {
		return rect{0, 0, w, h}, rect{}, false
	}

	pct := a.cfg.PreviewSpec.Percent
	if pct < 10 || pct > 90 {
		pct = 50
	}

	switch a.cfg.PreviewSpec.Pos {
	case PreviewRight:
		pw := (w * pct) / 100
		if pw < 10 || w-pw < 12 {
			return rect{0, 0, w, h}, rect{}, false
		}
		return rect{0, 0, w - pw, h}, rect{w - pw, 0, pw, h}, true
	case PreviewLeft:
		pw := (w * pct) / 100
		if pw < 10 || w-pw < 12 {
			return rect{0, 0, w, h}, rect{}, false
		}
		return rect{pw, 0, w - pw, h}, rect{0, 0, pw, h}, true
	case PreviewDown:
		ph := (h * pct) / 100
		if ph < 4 || h-ph < 4 {
			return rect{0, 0, w, h}, rect{}, false
		}
		return rect{0, 0, w, h - ph}, rect{0, h - ph, w, ph}, true
	case PreviewUp:
		ph := (h * pct) / 100
		if ph < 4 || h-ph < 4 {
			return rect{0, 0, w, h}, rect{}, false
		}
		return rect{0, ph, w, h - ph}, rect{0, 0, w, ph}, true
	}
	return rect{0, 0, w, h}, rect{}, false
}

func (a *App) listHeight() int {
	mainRect, _, _ := a.computeLayout()
	// Reserve 1 row for prompt, 1 row for info/status, +1 if header is set
	overhead := 2
	if a.cfg.Header != "" {
		overhead++
	}
	lh := mainRect.h - overhead
	if lh < 1 {
		lh = 1
	}
	return lh
}

func (a *App) isMouseInPreview(mx, my int) bool {
	if a.inlineMode {
		return false
	}
	_, prevRect, hasPrev := a.computeLayout()
	if !hasPrev {
		return false
	}
	x, y := mx-1, my-1
	return x >= prevRect.x && x < prevRect.x+prevRect.w && y >= prevRect.y && y < prevRect.y+prevRect.h
}

func (a *App) handleMouseClick(mx, my int) (bool, RunResult) {
	if a.inlineMode {
		return false, RunResult{}
	}
	mainRect, _, _ := a.computeLayout()
	x, y := mx-1, my-1
	if x < mainRect.x || x >= mainRect.x+mainRect.w || y < mainRect.y || y >= mainRect.y+mainRect.h {
		return false, RunResult{}
	}
	relY := y - mainRect.y
	lh := a.listHeight()

	var clickedRow int
	if a.cfg.Layout == LayoutReverse {
		listStart := 2
		if a.cfg.Header != "" {
			listStart = 3
		}
		if relY < listStart || relY >= listStart+lh {
			return false, RunResult{}
		}
		clickedRow = relY - listStart
	} else {
		if relY < 0 || relY >= lh {
			return false, RunResult{}
		}
		clickedRow = (lh - 1) - relY
	}

	idx := a.scrollOffset + clickedRow
	if idx < 0 || idx >= len(a.result.Matches) {
		return false, RunResult{}
	}

	now := time.Now()
	if idx == a.lastClickIdx && now.Sub(a.lastClickTime) < 350*time.Millisecond {
		a.selIdx = idx
		return true, a.acceptSelection()
	}
	a.selIdx = idx
	a.lastClickIdx = idx
	a.lastClickTime = now
	a.requestPreviewIfChanged()
	return false, RunResult{}
}

// Render builds the entire frame into a single buffer and flushes it atomically.
func (a *App) render() {
	buf := &a.frameBuf
	buf.Reset()

	// Synchronized output start (DEC mode 2026) eliminates tearing/flicker on modern terminals
	buf.WriteString("\x1b[?2026h\x1b[?25l")

	mainRect, prevRect, hasPreview := a.computeLayout()

	// Pre-render main pane lines and preview pane lines as flat rows of [0..viewH-1]
	mainRows := a.renderMainRows(mainRect.w, mainRect.h)
	var prevRows []string
	if hasPreview {
		prevRows = a.renderPreviewRows(prevRect.w, prevRect.h)
	}

	if a.inlineMode {
		// Move back to top of previously drawn inline block
		if a.inlineDrawnH > 1 {
			fmt.Fprintf(buf, "\x1b[%dA", a.inlineDrawnH-1)
		}
		buf.WriteByte('\r')
		for row := 0; row < a.viewH; row++ {
			a.writeCompositeRow(buf, row, mainRect, prevRect, hasPreview, mainRows, prevRows)
			buf.WriteString("\x1b[0m\x1b[K")
			if row < a.viewH-1 {
				buf.WriteString("\r\n")
			}
		}
		a.inlineDrawnH = a.viewH
		// Position cursor in prompt line
		promptRow, promptCol := a.promptCursorPos(mainRect)
		up := (a.viewH - 1) - promptRow
		if up > 0 {
			fmt.Fprintf(buf, "\x1b[%dA", up)
		}
		fmt.Fprintf(buf, "\r\x1b[%dC", promptCol)
		// Wait: we must remember we moved cursor up for prompt; on next render inlineDrawnH expects cursor at bottom!
		// To keep inline cursor tracking exact and simple, track offset from top:
		// Actually, let's move cursor to promptRow and store inlineDrawnH = promptRow + 1?
		// Even simpler: adjust inlineDrawnH to promptRow+1 when cursor is left on promptRow, and clear with \x1b[J on exit!
		a.inlineDrawnH = promptRow + 1
	} else {
		for row := 0; row < a.viewH; row++ {
			fmt.Fprintf(buf, "\x1b[%d;1H", row+1)
			a.writeCompositeRow(buf, row, mainRect, prevRect, hasPreview, mainRows, prevRows)
			buf.WriteString("\x1b[0m\x1b[K")
		}
		promptRow, promptCol := a.promptCursorPos(mainRect)
		fmt.Fprintf(buf, "\x1b[%d;%dH", promptRow+1, promptCol+1)
	}

	buf.WriteString("\x1b[?25h\x1b[?2026l")
	_, _ = a.tty.Write(buf.Bytes())
}

func (a *App) clearInlineArea() {
	var buf bytes.Buffer
	if a.inlineDrawnH > 1 {
		fmt.Fprintf(&buf, "\x1b[%dA", a.inlineDrawnH-1)
	}
	buf.WriteString("\r\x1b[0m\x1b[J")
	_, _ = a.tty.Write(buf.Bytes())
}

func (a *App) writeCompositeRow(
	buf *bytes.Buffer,
	row int,
	mainRect, prevRect rect,
	hasPreview bool,
	mainRows, prevRows []string,
) {
	if !hasPreview {
		if row < len(mainRows) {
			buf.WriteString(mainRows[row])
		}
		return
	}

	switch a.cfg.PreviewSpec.Pos {
	case PreviewRight:
		if row < len(mainRows) {
			buf.WriteString(mainRows[row])
		}
		buf.WriteString("\x1b[0m")
		if row < len(prevRows) {
			buf.WriteString(prevRows[row])
		}
	case PreviewLeft:
		if row < len(prevRows) {
			buf.WriteString(prevRows[row])
		}
		buf.WriteString("\x1b[0m")
		if row < len(mainRows) {
			buf.WriteString(mainRows[row])
		}
	case PreviewDown:
		if row < mainRect.h {
			if row < len(mainRows) {
				buf.WriteString(mainRows[row])
			}
		} else {
			pr := row - prevRect.y
			if pr >= 0 && pr < len(prevRows) {
				buf.WriteString(prevRows[pr])
			}
		}
	case PreviewUp:
		if row < prevRect.h {
			if row < len(prevRows) {
				buf.WriteString(prevRows[row])
			}
		} else {
			mr := row - mainRect.y
			if mr >= 0 && mr < len(mainRows) {
				buf.WriteString(mainRows[mr])
			}
		}
	}
}

func (a *App) promptCursorPos(mainRect rect) (row int, col int) {
	if a.cfg.Layout == LayoutReverse {
		row = mainRect.y
	} else {
		row = mainRect.y + mainRect.h - 1
	}
	promptW := term.StringWidth(a.cfg.Prompt)
	queryBeforeCursor := term.StringWidth(string(a.query[:a.cursor]))
	col = mainRect.x + promptW + queryBeforeCursor
	maxCol := mainRect.x + mainRect.w - 1
	if col > maxCol {
		col = maxCol
	}
	return row, col
}

func (a *App) renderMainRows(w, h int) []string {
	rows := make([]string, h)
	lh := h - 2
	hasHeader := a.cfg.Header != ""
	if hasHeader {
		lh--
	}
	if lh < 0 {
		lh = 0
	}

	promptLine := a.renderPromptLine(w)
	infoLine := a.renderInfoLine(w)
	var headerLine string
	if hasHeader {
		headerLine = padOrTruncateStyled("\x1b[36m  "+a.cfg.Header+"\x1b[0m", w)
	}

	if a.cfg.Layout == LayoutReverse {
		idx := 0
		if idx < h {
			rows[idx] = promptLine
			idx++
		}
		if idx < h {
			rows[idx] = infoLine
			idx++
		}
		if hasHeader && idx < h {
			rows[idx] = headerLine
			idx++
		}
		for i := 0; i < lh && idx < h; i++ {
			matchIdx := a.scrollOffset + i
			rows[idx] = a.renderItemRow(matchIdx, w)
			idx++
		}
	} else {
		// Default layout: list grows upward from bottom, then optional header, then info, then prompt at very bottom.
		for i := 0; i < lh; i++ {
			matchIdx := a.scrollOffset + i
			rowIdx := (lh - 1) - i
			if rowIdx >= 0 && rowIdx < h {
				rows[rowIdx] = a.renderItemRow(matchIdx, w)
			}
		}
		idx := lh
		if hasHeader && idx < h {
			rows[idx] = headerLine
			idx++
		}
		if idx < h {
			rows[idx] = infoLine
			idx++
		}
		if idx < h {
			rows[idx] = promptLine
		}
	}

	for i := range rows {
		if rows[i] == "" {
			rows[i] = strings.Repeat(" ", w)
		}
	}
	return rows
}

func (a *App) renderPromptLine(w int) string {
	var b strings.Builder
	// Bright cyan bold prompt
	b.WriteString("\x1b[1;36m")
	b.WriteString(a.cfg.Prompt)
	b.WriteString("\x1b[0;1m")

	avail := w - term.StringWidth(a.cfg.Prompt)
	if avail < 1 {
		avail = 1
	}

	qStr := string(a.query)
	// Truncate or scroll query horizontally if longer than avail
	if term.StringWidth(qStr) > avail {
		// Keep cursor visible
		start := 0
		for start < a.cursor && term.StringWidth(string(a.query[start:a.cursor])) >= avail {
			start++
		}
		qStr = string(a.query[start:])
	}

	used := term.StringWidth(a.cfg.Prompt)
	for _, r := range qStr {
		rw := term.RuneWidth(r)
		if used+rw > w {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	b.WriteString("\x1b[0m")
	if used < w {
		b.WriteString(strings.Repeat(" ", w-used))
	}
	return b.String()
}

func (a *App) renderInfoLine(w int) string {
	var b strings.Builder
	matched := len(a.result.Matches)
	total := a.st.Total()

	var prefix string
	if !a.st.IsDone() {
		prefix = "\x1b[32m" + spinnerFrames[a.spinnerIdx] + "\x1b[0m "
	} else {
		prefix = "\x1b[33m●\x1b[0m "
	}

	stats := fmt.Sprintf("%d/%d", matched, total)
	if len(a.selectedOrder) > 0 {
		stats += fmt.Sprintf(" (%d)", len(a.selectedOrder))
	}

	b.WriteString("  ")
	b.WriteString(prefix)
	b.WriteString("\x1b[33m")
	b.WriteString(stats)
	b.WriteString("\x1b[0m")

	used := 2 + 2 + len(stats)
	if used+2 < w {
		b.WriteString(" \x1b[90m")
		lineLen := w - used - 1
		if lineLen > 0 {
			b.WriteString(strings.Repeat("─", lineLen))
		}
		b.WriteString("\x1b[0m")
	} else if used < w {
		b.WriteString(strings.Repeat(" ", w-used))
	}
	return b.String()
}

func (a *App) renderItemRow(matchIdx int, w int) string {
	if matchIdx < 0 || matchIdx >= len(a.result.Matches) {
		return strings.Repeat(" ", w)
	}

	mr := a.result.Matches[matchIdx]
	ref := mr.Ref()
	isCurrent := matchIdx == a.selIdx
	_, isMultiSel := a.selectedSet[ref]

	plain := a.result.Snapshot.PlainBytes(ref)
	raw := a.result.Snapshot.RawBytes(ref)
	meta := a.result.Snapshot.Meta(ref)

	// Compute exact highlight positions ONLY for visible rows
	var matchPos []int
	if a.result.Pattern != nil && !a.result.Pattern.IsEmpty() {
		a.posScratch = a.posScratch[:0]
		nonASCII := meta.Flags&store.FlagNonASCII != 0
		_, ok, pos := a.result.Pattern.Match(plain, nonASCII, int(meta.BaseOff), true, a.uiSlab, a.posScratch)
		if ok && len(pos) > 0 {
			slices.Sort(pos)
			matchPos = pos
		}
	}

	var b strings.Builder
	b.Grow(w + 64)

	// Gutter (2 columns): pointer + multi-select marker
	if isCurrent {
		b.WriteString("\x1b[48;5;236m\x1b[1;31m▌\x1b[0m\x1b[48;5;236m")
	} else {
		b.WriteString(" ")
	}
	if isMultiSel {
		b.WriteString("\x1b[1;35m●\x1b[0m")
		if isCurrent {
			b.WriteString("\x1b[48;5;236m")
		}
	} else {
		b.WriteByte(' ')
	}

	avail := w - 2
	if avail < 1 {
		b.WriteString("\x1b[0m")
		return b.String()
	}

	if a.cfg.ANSI && meta.Flags&store.FlagHasANSI != 0 {
		used := writeANSILine(&b, raw, avail, isCurrent)
		if used < avail {
			b.WriteString(strings.Repeat(" ", avail-used))
		}
		b.WriteString("\x1b[0m")
		return b.String()
	}

	// Render plain text with matched character highlights
	used := 0
	posIdx := 0
	if isCurrent {
		b.WriteString("\x1b[1;37m")
	}

	for off := 0; off < len(plain); {
		r, sz := utf8.DecodeRune(plain[off:])
		// Advance posIdx past any duplicate indices
		for posIdx < len(matchPos) && matchPos[posIdx] < off {
			posIdx++
		}
		isMatched := posIdx < len(matchPos) && matchPos[posIdx] == off

		// Render tabs as 4 spaces (or 2 spaces)
		if r == '\t' {
			r = ' '
		}
		if r < 0x20 {
			off += sz
			continue
		}

		rw := term.RuneWidth(r)
		if used+rw > avail {
			// Show ellipsis on truncation if space allows
			break
		}

		if isMatched {
			if isCurrent {
				b.WriteString("\x1b[1;32;48;5;236m")
			} else {
				b.WriteString("\x1b[1;32m")
			}
			b.WriteRune(r)
			if isCurrent {
				b.WriteString("\x1b[0;1;37;48;5;236m")
			} else {
				b.WriteString("\x1b[0m")
			}
		} else {
			b.WriteRune(r)
		}
		used += rw
		off += sz
	}

	if used < avail {
		b.WriteString(strings.Repeat(" ", avail-used))
	}
	b.WriteString("\x1b[0m")
	return b.String()
}

func (a *App) renderPreviewRows(w, h int) []string {
	rows := make([]string, h)
	if w < 4 || h < 3 {
		for i := range rows {
			rows[i] = strings.Repeat(" ", w)
		}
		return rows
	}

	innerW := w - 2
	innerH := h - 2

	// Top border with optional scroll indicator
	title := ""
	if len(a.previewLines) > 0 {
		title = fmt.Sprintf(" %d/%d ", a.previewScroll+1, len(a.previewLines))
	}
	if len(title) > innerW {
		title = ""
	}
	topLine := "\x1b[90m╭" + strings.Repeat("─", innerW-len(title)) + title + "╮\x1b[0m"
	rows[0] = topLine

	// Content rows
	for i := 0; i < innerH; i++ {
		var content string
		if a.previewErr != "" && i == 0 {
			content = padOrTruncateStyled("\x1b[31m"+a.previewErr+"\x1b[0m", innerW)
		} else {
			lineIdx := a.previewScroll + i
			if lineIdx >= 0 && lineIdx < len(a.previewLines) {
				content = renderPreviewContentLine(a.previewLines[lineIdx], innerW)
			} else {
				content = strings.Repeat(" ", innerW)
			}
		}
		rows[1+i] = "\x1b[90m│\x1b[0m" + content + "\x1b[0m\x1b[90m│\x1b[0m"
	}

	// Bottom border
	rows[h-1] = "\x1b[90m╰" + strings.Repeat("─", innerW) + "╯\x1b[0m"
	return rows
}

func renderPreviewContentLine(line string, width int) string {
	var b strings.Builder
	b.Grow(width + 16)
	used := writeANSILine(&b, []byte(line), width, false)
	if used < width {
		b.WriteString(strings.Repeat(" ", width-used))
	}
	b.WriteString("\x1b[0m")
	return b.String()
}

func padOrTruncateStyled(s string, width int) string {
	var b strings.Builder
	used := writeANSILine(&b, []byte(s), width, false)
	if used < width {
		b.WriteString(strings.Repeat(" ", width-used))
	}
	b.WriteString("\x1b[0m")
	return b.String()
}

// writeANSILine writes bytes containing optional ANSI SGR escape sequences while
// enforcing a strict display cell width limit. Returns cells written.
func writeANSILine(b *strings.Builder, raw []byte, maxWidth int, keepBG bool) int {
	return writeANSILineBuilder(b, raw, maxWidth, keepBG)
}

type stringWriter interface {
	WriteByte(byte) error
	WriteString(string) (int, error)
	WriteRune(rune) (int, error)
}

func writeANSILineBuilder(b stringWriter, raw []byte, maxWidth int, keepBG bool) int {
	used := 0
	i := 0
	n := len(raw)
	for i < n {
		if raw[i] == 0x1b && i+1 < n {
			start := i
			i++
			switch raw[i] {
			case '[':
				i++
				for i < n && (raw[i] < 0x40 || raw[i] > 0x7e) {
					i++
				}
				if i < n {
					// Preserve only SGR ('m') sequences to avoid cursor movement corrupting TUI
					if raw[i] == 'm' {
						_, _ = b.WriteString(string(raw[start : i+1]))
						if keepBG {
							_, _ = b.WriteString("\x1b[48;5;236m")
						}
					}
					i++
				}
			case ']':
				i++
				for i < n {
					if raw[i] == 0x07 {
						i++
						break
					}
					if raw[i] == 0x1b && i+1 < n && raw[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default:
				i++
			}
			continue
		}

		r, sz := utf8.DecodeRune(raw[i:])
		i += sz
		if r == '\t' {
			// Expand tab to up to 4 spaces
			spaces := 4 - (used % 4)
			for s := 0; s < spaces && used < maxWidth; s++ {
				_ = b.WriteByte(' ')
				used++
			}
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		rw := term.RuneWidth(r)
		if used+rw > maxWidth {
			break
		}
		_, _ = b.WriteRune(r)
		used += rw
	}
	return used
}
