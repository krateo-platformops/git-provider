package copier

import (
	"os"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/tools/template"
)

func writeMode(t *testing.T, fs billy.Filesystem, path string, mode os.FileMode) {
	t.Helper()
	f, err := fs.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	require.NoError(t, err)
	_, err = f.Write([]byte("content"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func requireExecutable(t *testing.T, fs billy.Filesystem, path string, want bool) {
	t.Helper()
	info, err := fs.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, want, info.Mode()&0o100 != 0, "%s has mode %s", path, info.Mode())
}

// The filesystem in memory and the one on disk, which the clones use.
func targets() map[string]func(t *testing.T) billy.Filesystem {
	return map[string]func(t *testing.T) billy.Filesystem{
		"memory": func(*testing.T) billy.Filesystem { return memfs.New() },
		"disk":   func(t *testing.T) billy.Filesystem { return osfs.New(t.TempDir()) },
	}
}

func copyWithModes(t *testing.T, from, to billy.Filesystem, override bool, opts ...Option) {
	t.Helper()
	co, err := NewCopier(from, to, append([]Option{WithSourceModes()}, opts...)...)
	require.NoError(t, err)
	require.NoError(t, co.Copy(override))
}

func TestCopyGivesANewFileTheModeOfTheSource(t *testing.T) {
	for name, target := range targets() {
		for _, override := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				from, to := memfs.New(), target(t)
				writeMode(t, from, "/run.sh", 0o755)
				writeMode(t, from, "/app.yaml", 0o644)
				writeMode(t, from, "/{% .team %}.sh", 0o755)

				copyWithModes(t, from, to, override,
					WithGoTemplate([]template.TemplateValue{{Key: "team", Value: "blue"}}))

				requireExecutable(t, to, "/run.sh", true)
				requireExecutable(t, to, "/app.yaml", false)
				requireExecutable(t, to, "/blue.sh", true)
			})
		}
	}
}

func TestCopyChangesTheModeOfAFileOnlyWhenItOverrides(t *testing.T) {
	for name, target := range targets() {
		t.Run(name, func(t *testing.T) {
			from, to := memfs.New(), target(t)
			writeMode(t, from, "/run.sh", 0o755)
			writeMode(t, from, "/app.yaml", 0o644)
			writeMode(t, to, "/run.sh", 0o644)
			writeMode(t, to, "/app.yaml", 0o755)

			copyWithModes(t, from, to, false)
			requireExecutable(t, to, "/run.sh", false)
			requireExecutable(t, to, "/app.yaml", true)

			copyWithModes(t, from, to, true)
			requireExecutable(t, to, "/run.sh", true)
			requireExecutable(t, to, "/app.yaml", false)
		})
	}
}

// A LocalResource does not ask for the modes of its source.
func TestCopyWithoutSourceModesKeepsTheMode(t *testing.T) {
	for name, target := range targets() {
		t.Run(name, func(t *testing.T) {
			from, to := memfs.New(), target(t)
			writeMode(t, from, "/app.yaml", 0o644)
			writeMode(t, to, "/app.yaml", 0o755)

			co, err := NewCopier(from, to)
			require.NoError(t, err)
			require.NoError(t, co.Copy(true))

			requireExecutable(t, to, "/app.yaml", true)
		})
	}
}

func TestWriteSourceFile(t *testing.T) {
	for name, target := range targets() {
		t.Run(name, func(t *testing.T) {
			to := target(t)
			for _, executable := range []bool{true, false, true} {
				mode := os.FileMode(0o644)
				if executable {
					mode = 0o755
				}
				require.NoError(t, WriteSourceFile(to, "/folder/run.sh", []byte("content"), mode))
				requireExecutable(t, to, "/folder/run.sh", executable)
			}
		})
	}
}
