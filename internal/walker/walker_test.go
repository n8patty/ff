package walker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/n8patty/ff/internal/store"
)

func createFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func collectPaths(st *store.Store) []string {
	snap := st.Snapshot()
	out := make([]string, 0, snap.Total)
	for ci, ch := range snap.Chunks {
		for ii := 0; ii < ch.Len(); ii++ {
			out = append(out, string(snap.PlainBytes(store.ItemRef{ChunkIdx: uint32(ci), ItemIdx: uint32(ii)})))
		}
	}
	slices.Sort(out)
	return out
}

func TestWalkerGitignoreAndHidden(t *testing.T) {
	root := t.TempDir()

	createFile(t, filepath.Join(root, ".gitignore"), "*.log\n!keep.log\nbuild/\n/rootonly.txt\n**/secret/**\n")
	createFile(t, filepath.Join(root, "main.go"), "package main")
	createFile(t, filepath.Join(root, "debug.log"), "ignored")
	createFile(t, filepath.Join(root, "keep.log"), "kept")
	createFile(t, filepath.Join(root, "rootonly.txt"), "ignored at root")
	createFile(t, filepath.Join(root, "sub/rootonly.txt"), "kept in sub")
	createFile(t, filepath.Join(root, "build/out.bin"), "ignored dir")
	createFile(t, filepath.Join(root, "a/secret/key.pem"), "ignored globstar")
	createFile(t, filepath.Join(root, ".hidden_file"), "hidden")
	createFile(t, filepath.Join(root, ".git/HEAD"), "git internal")
	createFile(t, filepath.Join(root, "sub/.gitignore"), "*.tmp\n")
	createFile(t, filepath.Join(root, "sub/a.tmp"), "ignored in sub")
	createFile(t, filepath.Join(root, "sub/b.go"), "kept in sub")

	// Default walk: respects .gitignore, skips hidden & .git
	st := store.New(false)
	Walk(context.Background(), Options{Root: root}, st, nil)
	got := collectPaths(st)
	want := []string{
		"keep.log",
		"main.go",
		"sub/b.go",
		"sub/rootonly.txt",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("default walk:\ngot:  %v\nwant: %v", got, want)
	}

	// With Hidden=true (still skips .git and respects .gitignore)
	stHidden := store.New(false)
	Walk(context.Background(), Options{Root: root, Hidden: true}, stHidden, nil)
	gotHidden := collectPaths(stHidden)
	if !slices.Contains(gotHidden, ".hidden_file") {
		t.Fatalf("expected .hidden_file in hidden walk, got %v", gotHidden)
	}
	if slices.Contains(gotHidden, ".git/HEAD") {
		t.Fatalf("expected .git/HEAD to remain skipped, got %v", gotHidden)
	}

	// With MaxDepth=1
	stDepth := store.New(false)
	Walk(context.Background(), Options{Root: root, MaxDepth: 1}, stDepth, nil)
	gotDepth := collectPaths(stDepth)
	wantDepth := []string{"keep.log", "main.go"}
	if !slices.Equal(gotDepth, wantDepth) {
		t.Fatalf("max-depth 1:\ngot:  %v\nwant: %v", gotDepth, wantDepth)
	}
}
