package copier

import (
	"errors"
	"os"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
)

func requireContent(t *testing.T, fs billy.Filesystem, path, want string) {
	t.Helper()
	if got := readFile(t, fs, path); got != want {
		t.Fatalf("%s is %q, want %q", path, got, want)
	}
}

func requireAbsent(t *testing.T, fs billy.Filesystem, path string) {
	t.Helper()
	if _, err := fs.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: %v, want it absent", path, err)
	}
}

func copyWith(t *testing.T, from, to billy.Filesystem, override bool, opts ...Option) error {
	t.Helper()
	co, err := NewCopier(from, to, opts...)
	if err != nil {
		t.Fatalf("failed to create copier: %v", err)
	}
	return co.Copy(override)
}

func TestCopyOfACloneTakesItsContent(t *testing.T) {
	for _, override := range []bool{true, false} {
		from, to := memfs.New(), memfs.New()
		writeFile(t, from, "/.git/HEAD", "of the source")
		writeFile(t, from, "/.github/workflow.yaml", "content")
		writeFile(t, from, "/.gitignore", "content")

		if err := copyWith(t, from, to, override, WithSourceClone()); err != nil {
			t.Fatalf("copy failed: %v", err)
		}

		requireAbsent(t, to, "/.git")
		requireContent(t, to, "/.github/workflow.yaml", "content")
		requireContent(t, to, "/.gitignore", "content")
	}
}
