package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
	"github.com/krateoplatformops/git-provider/internal/tools/copier"
)

var linkTargets = map[string]string{
	"absolute":                "/folder/file.txt",
	"absolute-nothing-there":  "/missing/file.txt",
	"relative":                "file.txt",
	"relative-nothing-there":  "missing.txt",
	"relative-through-parent": "../folder/file.txt",
}

// cloneWithLink clones a repository in which folder/link is a symbolic link to target.
func cloneWithLink(t *testing.T, target string) (*gittest.Repo, *Repo) {
	t.Helper()
	origin := gittest.NewRepo(t, "main")
	origin.Commit("seed")
	origin.WriteFile("folder/file.txt", "content", "add a file")
	origin.WriteFile("folder/link", "content", "add a second file")
	origin.ReplaceByLink("folder/link", target, "make it a link")

	repo, err := Clone(context.Background(), CloneOptions{URL: origin.URL, Branch: "main", HomeDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.Cleanup() })
	return origin, repo
}

// hashEveryFile makes the index older than every file of the clone. go-git takes the hash of a file
// that is older than the index from the index, and computes it for every other file.
func hashEveryFile(t *testing.T, repo *Repo) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(repo.tmpDir, ".git", "index"), old, old))
}

func requireClean(t *testing.T, repo *Repo, want bool) {
	t.Helper()
	wt, err := repo.repo.Worktree()
	require.NoError(t, err)
	status, err := wt.Status()
	require.NoError(t, err)
	require.Equal(t, want, status.IsClean(), "status:\n%s", status)
}

func TestCheckoutWithALink(t *testing.T) {
	for name, target := range linkTargets {
		t.Run(name, func(t *testing.T) {
			_, repo := cloneWithLink(t, target)
			hashEveryFile(t, repo)
			require.NoError(t, repo.Branch("main", nil))
		})
	}
}

func TestUnchangedCloneWithALinkIsClean(t *testing.T) {
	for name, target := range linkTargets {
		t.Run(name, func(t *testing.T) {
			origin, repo := cloneWithLink(t, target)
			hashEveryFile(t, repo)
			requireClean(t, repo, true)

			_, err := repo.Commit(".", "nothing", &IndexOptions{})
			require.ErrorIs(t, err, NoErrAlreadyUpToDate)
			head, err := repo.GetLatestCommit("main")
			require.NoError(t, err)
			require.Equal(t, origin.Head(), head)
		})
	}
}

func TestChangedLinkIsCommitted(t *testing.T) {
	_, repo := cloneWithLink(t, "/folder/file.txt")
	// The same length, so only the target tells them apart.
	require.NoError(t, repo.FS().Remove("folder/link"))
	require.NoError(t, repo.FS().Symlink("/folder/FILE.txt", "folder/link"))
	hashEveryFile(t, repo)
	requireClean(t, repo, false)

	hash, err := repo.Commit(".", "change the link", &IndexOptions{})
	require.NoError(t, err)
	commit, err := repo.repo.CommitObject(hash)
	require.NoError(t, err)
	file, err := commit.File("folder/link")
	require.NoError(t, err)
	content, err := file.Contents()
	require.NoError(t, err)
	require.Equal(t, "/folder/FILE.txt", content)
}

// entryOf is what ReadDir says about the file name of dir.
func entryOf(t *testing.T, fs billy.Filesystem, dir, name string) os.FileInfo {
	t.Helper()
	entries, err := fs.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.Name() == name {
			return entry
		}
	}
	require.Fail(t, "not in the folder", name)
	return nil
}

func TestLengthOfALinkIsTheLengthOfItsTarget(t *testing.T) {
	filesystems := map[string]func(t *testing.T) billy.Filesystem{
		"clone": func(t *testing.T) billy.Filesystem {
			fs, _, err := cloneFilesystems(t.TempDir())
			require.NoError(t, err)
			return fs
		},
		"chroot": func(t *testing.T) billy.Filesystem {
			fs, _, err := cloneFilesystems(t.TempDir())
			require.NoError(t, err)
			fs, err = fs.Chroot("below")
			require.NoError(t, err)
			return fs
		},
	}
	for fsName, newFS := range filesystems {
		for name, target := range linkTargets {
			t.Run(fsName+"/"+name, func(t *testing.T) {
				fs := newFS(t)
				require.NoError(t, util.WriteFile(fs, "folder/file.txt", []byte("content"), 0o644))
				require.NoError(t, fs.Symlink(target, "folder/link"))

				link, err := fs.Lstat("folder/link")
				require.NoError(t, err)
				file, err := fs.Lstat("folder/file.txt")
				require.NoError(t, err)
				for _, info := range []os.FileInfo{link, entryOf(t, fs, "folder", "link")} {
					require.Equal(t, int64(len(target)), info.Size())
					require.Equal(t, "link", info.Name())
					require.NotZero(t, info.Mode()&os.ModeSymlink)
				}
				for _, info := range []os.FileInfo{file, entryOf(t, fs, "folder", "file.txt")} {
					require.Equal(t, int64(len("content")), info.Size())
				}
			})
		}
	}
}

func TestModeIsSetThroughTheFilesOfAClone(t *testing.T) {
	fs, _, err := cloneFilesystems(t.TempDir())
	require.NoError(t, err)
	below, err := fs.Chroot("below")
	require.NoError(t, err)
	for _, fs := range []billy.Filesystem{fs, below} {
		for _, mode := range []os.FileMode{0o644, 0o755, 0o644} {
			require.NoError(t, copier.WriteSourceFile(fs, "/run.sh", []byte("content"), mode))
			info, err := os.Stat(filepath.Join(fs.Root(), "run.sh"))
			require.NoError(t, err)
			require.True(t, copier.SameMode(mode, info.Mode()), "want %s, have %s", mode, info.Mode())
		}
	}
}

// The .git folder is not wrapped.
func TestGitFolderOfACloneIsThePlainFilesystem(t *testing.T) {
	dir := t.TempDir()
	_, dotGit, err := cloneFilesystems(dir)
	require.NoError(t, err)
	require.IsType(t, osfs.New(dir), dotGit)
}

// unreadableLinks fails every Readlink, and only has the methods of billy.Filesystem.
type unreadableLinks struct{ billy.Filesystem }

func (unreadableLinks) Readlink(string) (string, error) { return "", os.ErrPermission }

func TestLinkThatCannotBeReadKeepsItsEntry(t *testing.T) {
	disk := osfs.New(t.TempDir())
	require.NoError(t, disk.Symlink("/folder/file.txt", "folder/link"))
	want, err := disk.Lstat("folder/link")
	require.NoError(t, err)
	require.NotZero(t, want.Size())

	fs := withLinkLengths(unreadableLinks{disk})
	got, err := fs.Lstat("folder/link")
	require.NoError(t, err)
	for _, info := range []os.FileInfo{got, entryOf(t, fs, "folder", "link")} {
		require.IsType(t, want, info)
		require.Equal(t, want.Size(), info.Size())
	}
}

// readOnly says that it can only read.
type readOnly struct{ billy.Filesystem }

func (readOnly) Capabilities() billy.Capability { return billy.ReadCapability }

func TestOptionalInterfacesAreThoseOfTheInnerFilesystem(t *testing.T) {
	disk := osfs.New(t.TempDir())

	_, ok := withLinkLengths(disk).(billy.Chmod)
	require.True(t, ok)
	_, ok = withLinkLengths(unreadableLinks{disk}).(billy.Chmod)
	require.False(t, ok, "the inner filesystem cannot change a mode")

	require.Equal(t, billy.Capabilities(disk), billy.Capabilities(withLinkLengths(disk)))
	require.Equal(t, billy.ReadCapability, billy.Capabilities(withLinkLengths(readOnly{disk})))
}
