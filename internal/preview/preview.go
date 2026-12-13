package preview

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxPreviewBytes = 256 * 1024
	debounceDelay   = 25 * time.Millisecond
)

// Result holds the rendered output lines from a preview command.
type Result struct {
	Lines []string
	Err   string
	Seq   uint64
}

// Runner executes preview shell commands asynchronously with debouncing and cancellation.
type Runner struct {
	cmdTemplate string
	onResult    func(Result)

	mu         sync.Mutex
	seq        uint64
	timer      *time.Timer
	cancelPrev context.CancelFunc
	closed     bool
}

// NewRunner creates an async preview runner.
func NewRunner(cmdTemplate string, onResult func(Result)) *Runner {
	return &Runner{
		cmdTemplate: cmdTemplate,
		onResult:    onResult,
	}
}

// Request schedules a preview command for the given item, selected items, index, and query.
// Any pending or running previous preview is cancelled immediately.
func (r *Runner) Request(item string, selected []string, itemIdx int, query string) {
	if r == nil || r.cmdTemplate == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}

	r.seq++
	mySeq := r.seq

	if r.timer != nil {
		r.timer.Stop()
	}
	if r.cancelPrev != nil {
		r.cancelPrev()
		r.cancelPrev = nil
	}

	if item == "" {
		go r.onResult(Result{Seq: mySeq})
		return
	}

	expanded := expandTemplate(r.cmdTemplate, item, selected, itemIdx, query)

	r.timer = time.AfterFunc(debounceDelay, func() {
		r.run(mySeq, expanded)
	})
}

// Close cancels any active preview command and prevents future runs.
func (r *Runner) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
	}
	if r.cancelPrev != nil {
		r.cancelPrev()
		r.cancelPrev = nil
	}
	r.mu.Unlock()
}

func (r *Runner) run(seq uint64, cmdStr string) {
	r.mu.Lock()
	if r.closed || r.seq != seq {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	r.cancelPrev = cancel
	r.mu.Unlock()

	defer cancel()

	cmd := exec.Command("/bin/sh", "-c", cmdStr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var out limitedBuffer
	out.limit = maxPreviewBytes
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Start(); err != nil {
		r.deliver(Result{Err: err.Error(), Seq: seq})
		return
	}

	// Kill the entire process group if ctx is cancelled so child pipelines don't leak.
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	select {
	case <-ctx.Done():
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		<-doneCh
		return
	case <-doneCh:
	}

	raw := out.buf.Bytes()
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	raw = bytes.ReplaceAll(raw, []byte("\r"), []byte("\n"))
	text := string(raw)
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	r.deliver(Result{Lines: lines, Seq: seq})
}

func (r *Runner) deliver(res Result) {
	r.mu.Lock()
	stale := r.closed || r.seq != res.Seq
	r.mu.Unlock()
	if stale {
		return
	}
	if r.onResult != nil {
		r.onResult(res)
	}
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// expandTemplate substitutes {}, {+}, {q}, {n} with safely shell-quoted values.
func expandTemplate(tmpl, item string, selected []string, idx int, query string) string {
	quotedItem := shellQuote(item)
	var quotedPlus string
	if len(selected) > 0 {
		parts := make([]string, len(selected))
		for i, s := range selected {
			parts[i] = shellQuote(s)
		}
		quotedPlus = strings.Join(parts, " ")
	} else {
		quotedPlus = quotedItem
	}

	replacer := strings.NewReplacer(
		"{}", quotedItem,
		"{+}", quotedPlus,
		"{q}", shellQuote(query),
		"{n}", strconv.Itoa(idx),
	)
	return replacer.Replace(tmpl)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
