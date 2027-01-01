package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveWritePathFollowsDanglingAndNestedSymlinks(t *testing.T) {
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	api := filepath.Join(root, "api")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(api, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "docs", "new.txt"), filepath.Join(api, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "docs"), filepath.Join(api, "link")); err != nil {
		t.Fatal(err)
	}

	got, err := resolveWritePath(filepath.Join(api, "alias"))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(docs, "new.txt")
	if got != want {
		t.Fatalf("dangling symlink resolved to %q, want %q", got, want)
	}

	got, err = resolveWritePath(filepath.Join(api, "link", "new", "sub", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want = filepath.Join(docs, "new", "sub", "file.txt")
	if got != want {
		t.Fatalf("nested missing path resolved to %q, want %q", got, want)
	}
}
