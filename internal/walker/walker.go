package walker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/n8patty/ff/internal/store"
)

// Options configures the parallel filesystem walker.
type Options struct {
	Root        string
	Hidden      bool // include dotfiles and dot-directories (still skips .git unless NoIgnore)
	NoIgnore    bool // disable .gitignore filtering and .git skipping
	MaxDepth    int  // 0 means unlimited
	Workers     int  // 0 uses min(GOMAXPROCS*2, 16)
	IncludeDirs bool // emit directory paths too (default false: files only)
}

type dirTask struct {
	absPath string
	relPath string
	depth   int
	ignores *ignoreChain
}

// Walk traverses opts.Root in parallel, streaming discovered relative paths into st.
// It calls st.MarkDone() when finished and notifies onProgress (if non-nil) as batches arrive.
func Walk(ctx context.Context, opts Options, st *store.Store, onProgress func()) {
	defer st.MarkDone()

	root := opts.Root
	if root == "" {
		root = "."
	}
	root = filepath.Clean(root)

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0) * 2
		if workers < 4 {
			workers = 4
		}
		if workers > 16 {
			workers = 16
		}
	}

	var rootIgnores *ignoreChain
	if !opts.NoIgnore {
		rootIgnores = loadGitignore(nil, root, "")
	}

	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	queue := make([]dirTask, 0, 256)
	queue = append(queue, dirTask{
		absPath: root,
		relPath: "",
		depth:   0,
		ignores: rootIgnores,
	})
	active := 0
	done := false

	// Wake workers if context is cancelled.
	stopWake := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			mu.Lock()
			done = true
			cond.Broadcast()
			mu.Unlock()
		case <-stopWake:
		}
	}()
	defer close(stopWake)

	var wg sync.WaitGroup
	wg.Add(workers)

	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			const batchCap = 128
			batch := make([][]byte, 0, batchCap)
			subDirs := make([]dirTask, 0, 16)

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

			for {
				mu.Lock()
				for len(queue) == 0 && !done {
					if active == 0 {
						done = true
						cond.Broadcast()
						break
					}
					cond.Wait()
				}
				if done || ctx.Err() != nil {
					mu.Unlock()
					flush()
					return
				}
				// Pop from tail (LIFO keeps memory footprint tiny and cache hot)
				last := len(queue) - 1
				task := queue[last]
				queue = queue[:last]
				active++
				mu.Unlock()

				// Read directory without sorting (significantly faster than os.ReadDir).
				f, err := os.Open(task.absPath)
				if err == nil {
					entries, _ := f.ReadDir(-1)
					f.Close()

					subDirs = subDirs[:0]
					for _, ent := range entries {
						name := ent.Name()
						if name == "" {
							continue
						}

						isDir := ent.IsDir()
						// Skip .git directory unless --no-ignore
						if isDir && name == ".git" && !opts.NoIgnore {
							continue
						}
						// Skip hidden files/dirs unless --hidden
						if !opts.Hidden && name[0] == '.' {
							continue
						}

						var rel string
						if task.relPath == "" {
							rel = name
						} else {
							rel = task.relPath + "/" + name
						}

						if task.ignores != nil && task.ignores.isIgnored(rel, name, isDir) {
							continue
						}

						if isDir {
							if opts.IncludeDirs {
								batch = append(batch, []byte(rel+"/"))
								if len(batch) >= batchCap {
									flush()
								}
							}
							if opts.MaxDepth == 0 || task.depth+1 < opts.MaxDepth {
								absChild := filepath.Join(task.absPath, name)
								childIgnores := task.ignores
								if !opts.NoIgnore {
									childIgnores = loadGitignore(task.ignores, absChild, rel)
								}
								subDirs = append(subDirs, dirTask{
									absPath: absChild,
									relPath: rel,
									depth:   task.depth + 1,
									ignores: childIgnores,
								})
							}
						} else {
							batch = append(batch, []byte(rel))
							if len(batch) >= batchCap {
								flush()
							}
						}
					}
				}

				// Push discovered subdirectories and decrement active count atomically
				mu.Lock()
				if len(subDirs) > 0 && !done {
					queue = append(queue, subDirs...)
					cond.Broadcast()
				}
				active--
				if len(queue) == 0 && active == 0 {
					done = true
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}

	wg.Wait()
	st.MarkDone()
	if onProgress != nil {
		onProgress()
	}
}
