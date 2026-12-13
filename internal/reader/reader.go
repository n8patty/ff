package reader

import (
	"bytes"
	"context"
	"io"

	"github.com/n8patty/ff/internal/store"
)

// Options configures the streaming stdin reader.
type Options struct {
	Delim byte // '\n' by default, or 0 for --read0
}

// ReadStream reads delimited records from r in large chunks and appends them
// in batches to st. It calls st.MarkDone() when EOF or error is reached.
func ReadStream(ctx context.Context, r io.Reader, opts Options, st *store.Store, onProgress func()) error {
	defer st.MarkDone()

	delim := opts.Delim
	if delim == 0 && opts.Delim == 0 {
		// Caller passes '\n' explicitly for newline mode; 0 is NUL mode.
	}

	const (
		readBufSize = 256 * 1024
		batchCap    = 512
	)

	buf := make([]byte, readBufSize)
	var carry []byte
	batch := make([][]byte, 0, batchCap)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		st.AppendBatch(batch)
		batch = batch[:0]
		if onProgress != nil {
			onProgress()
		}
	}

	addLine := func(line []byte) {
		if delim == '\n' && len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		batch = append(batch, line)
		if len(batch) >= batchCap {
			flush()
		}
	}

	for {
		if ctx.Err() != nil {
			flush()
			return ctx.Err()
		}

		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			pos := 0

			// If there was a partial line from the previous read, complete it first.
			if len(carry) > 0 {
				idx := bytes.IndexByte(chunk, delim)
				if idx < 0 {
					carry = append(carry, chunk...)
					pos = n
				} else {
					carry = append(carry, chunk[:idx]...)
					// Make a copy or flush immediately because carry will be reused
					lineCopy := make([]byte, len(carry))
					copy(lineCopy, carry)
					carry = carry[:0]
					addLine(lineCopy)
					pos = idx + 1
				}
			}

			for pos < n {
				idx := bytes.IndexByte(chunk[pos:], delim)
				if idx < 0 {
					carry = append(carry[:0], chunk[pos:]...)
					break
				}
				// Note: chunk is backed by buf which will be overwritten on next Read(),
				// so we flush before the next Read() (Store.AppendBatch copies bytes into its slab).
				addLine(chunk[pos : pos+idx])
				pos += idx + 1
			}

			// Flush after every Read so slices referencing buf are copied into Store slabs
			// BEFORE buf is overwritten on the next Read, AND streaming UI sees updates immediately!
			flush()
		}

		if err != nil {
			if len(carry) > 0 {
				addLine(carry)
				carry = carry[:0]
			}
			flush()
			st.MarkDone()
			if onProgress != nil {
				onProgress()
			}
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
