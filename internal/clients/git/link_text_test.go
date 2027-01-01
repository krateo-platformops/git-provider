package git

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"
)

// bothViews returns the files of a new clone: as Repo.FS returns them, and as go-git gets them.
func bothViews(t *testing.T) (files, goGit billy.Filesystem) {
	t.Helper()
	files, _, err := cloneFilesystems(t.TempDir())
	require.NoError(t, err)
	return files, goGitFiles(files)
}

func worktreeOf(t *testing.T, repo *Repo) *git.Worktree {
	t.Helper()
	wt, err := repo.repo.Worktree()
	require.NoError(t, err)
	return wt
}

// requireLink checks the text of a link, and that both lengths of it are those of the text.
func requireLink(t *testing.T, fs billy.Filesystem, dir, name, want string) {
	t.Helper()
	link := fs.Join(dir, name)
	have, err := fs.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, want, have)
	info, err := fs.Lstat(link)
	require.NoError(t, err)
	for _, info := range []os.FileInfo{info, entryOf(t, fs, dir, name)} {
		require.NotZero(t, info.Mode()&os.ModeSymlink)
		require.Equal(t, int64(len(want)), info.Size())
	}
}

// commitAll commits every change of the files.
func commitAll(t *testing.T, repo *Repo) *object.Commit {
	t.Helper()
	hashEveryFile(t, repo)
	requireClean(t, repo, false)
	hash, err := repo.Commit(".", "change the files", &IndexOptions{})
	require.NoError(t, err)
	hashEveryFile(t, repo)
	requireClean(t, repo, true)
	commit, err := repo.repo.CommitObject(hash)
	require.NoError(t, err)
	return commit
}

func requireCommitted(t *testing.T, commit *object.Commit, name string, mode filemode.FileMode, content string) {
	t.Helper()
	file, err := commit.File(name)
	require.NoError(t, err)
	require.Equal(t, mode, file.Mode)
	have, err := file.Contents()
	require.NoError(t, err)
	require.Equal(t, content, have)
}

// Repo.FS reports the target that is stored, go-git's view the text that the repository holds.
func TestEachViewReportsItsTextOfALink(t *testing.T) {
	for target, stored := range map[string]string{
		"/a/b":    "/a/b",
		"/a//b":   "/a/b",
		"/a/":     "/a",
		"/a/../b": "/b",
		"/":       "/.",
		"a//b":    "a//b",
	} {
		t.Run(target, func(t *testing.T) {
			_, repo := cloneWithLink(t, target)
			requireLink(t, repo.FS(), "folder", "link", stored)
			requireLink(t, worktreeOf(t, repo).Filesystem, "folder", "link", target)
		})
	}
}

// Two branches hold the same path with two texts that are stored as the same target.
func TestBranchesWithTwoTextsOfALink(t *testing.T) {
	_, repo := cloneWithLink(t, "/a//b")
	require.NoError(t, repo.Branch("other", &CreateOpt{Create: true}))
	require.NoError(t, repo.FS().Remove("folder/link"))
	require.NoError(t, repo.FS().Symlink("/a/b", "folder/link"))
	requireCommitted(t, commitAll(t, repo), "folder/link", filemode.Symlink, "/a/b")

	for round := range 2 {
		for _, branch := range []struct{ name, target string }{{"main", "/a//b"}, {"other", "/a/b"}} {
			hashEveryFile(t, repo)
			require.NoError(t, repo.Branch(branch.name, nil))
			hashEveryFile(t, repo)
			requireClean(t, repo, true)
			requireLink(t, worktreeOf(t, repo).Filesystem, "folder", "link", branch.target)

			require.NoError(t, util.WriteFile(repo.FS(), "other.txt", []byte(fmt.Sprint(branch.name, round)), 0o644))
			requireCommitted(t, commitAll(t, repo), "folder/link", filemode.Symlink, branch.target)
		}
	}
}

func TestLinkReplacedByAnotherLinkIsCommitted(t *testing.T) {
	// /a/b is what is stored for the first link as well.
	for _, target := range []string{"/a/b", "/a/c", "a/b", "../a"} {
		t.Run(target, func(t *testing.T) {
			_, repo := cloneWithLink(t, "/a//b")
			require.NoError(t, repo.FS().Remove("folder/link"))
			require.NoError(t, repo.FS().Symlink(target, "folder/link"))
			requireCommitted(t, commitAll(t, repo), "folder/link", filemode.Symlink, target)
		})
	}
}

// The files are changed without any view of them.
func TestLinkReplacedFromOutsideIsCommitted(t *testing.T) {
	for _, tc := range []struct {
		target   string
		absolute bool
	}{{"/a/c", true}, {"a/c", false}} {
		t.Run(tc.target, func(t *testing.T) {
			_, repo := cloneWithLink(t, "/a//b")
			root := repo.FS().Root()
			link := filepath.Join(root, "folder", "link")
			require.NoError(t, os.Remove(link))
			onDisk := tc.target
			if tc.absolute {
				onDisk = filepath.Join(root, tc.target)
			}
			require.NoError(t, os.Symlink(onDisk, link))
			requireLink(t, worktreeOf(t, repo).Filesystem, "folder", "link", tc.target)
			requireCommitted(t, commitAll(t, repo), "folder/link", filemode.Symlink, tc.target)
		})
	}
}

func TestLinkReplacedByAFileIsCommitted(t *testing.T) {
	_, repo := cloneWithLink(t, "/a//b")
	require.NoError(t, repo.FS().Remove("folder/link"))
	require.NoError(t, util.WriteFile(repo.FS(), "folder/link", []byte("a file"), 0o644))
	requireCommitted(t, commitAll(t, repo), "folder/link", filemode.Regular, "a file")
}

func TestRemovedLinkIsCommitted(t *testing.T) {
	_, repo := cloneWithLink(t, "/a//b")
	require.NoError(t, repo.FS().Remove("folder/link"))
	_, err := commitAll(t, repo).File("folder/link")
	require.ErrorIs(t, err, object.ErrFileNotFound)
}

// go-git cannot add a folder in place of a file in one step, whatever the file was. So its status is
// checked first, and then the folder is committed after the removal.
func TestLinkReplacedByAFolderIsCommitted(t *testing.T) {
	_, repo := cloneWithLink(t, "/a//b")
	require.NoError(t, repo.FS().Remove("folder/link"))
	require.NoError(t, util.WriteFile(repo.FS(), "folder/link/new.txt", []byte("a file"), 0o644))
	hashEveryFile(t, repo)
	status, err := worktreeOf(t, repo).Status()
	require.NoError(t, err)
	require.Equal(t, git.Deleted, status.File("folder/link").Worktree)
	require.Contains(t, status, "folder/link/new.txt")
	require.Equal(t, git.Untracked, status.File("folder/link/new.txt").Worktree)

	require.NoError(t, util.RemoveAll(repo.FS(), "folder/link"))
	commitAll(t, repo)
	require.NoError(t, util.WriteFile(repo.FS(), "folder/link/new.txt", []byte("a file"), 0o644))
	requireCommitted(t, commitAll(t, repo), "folder/link/new.txt", filemode.Regular, "a file")
}

// Whatever view takes a link away, and in whatever way, its text is forgotten. In the end there is
// a link again with the same text on the disk as before, so nothing else tells them apart.
func TestTextOfALinkThatIsTakenAwayIsForgotten(t *testing.T) {
	for name, takeAway := range map[string]func(t *testing.T, fs billy.Filesystem){
		"removed": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Remove("folder/link"))
		},
		"removed-other-path": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Remove("/folder/./link"))
		},
		"removed-with-its-folder": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, util.RemoveAll(fs, "folder"))
		},
		"removed-below-the-folder": func(t *testing.T, fs billy.Filesystem) {
			below, err := fs.Chroot("folder")
			require.NoError(t, err)
			require.NoError(t, below.Remove("link"))
		},
		"removed-through-a-linked-folder": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Symlink("folder", "linked"))
			require.NoError(t, fs.Remove("linked/link"))
		},
		"renamed": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Rename("folder/link", "moved"))
			requireLink(t, fs, "", "moved", "/a/b")
		},
		"renamed-with-its-folder": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Rename("folder", "moved"))
			requireLink(t, fs, "moved", "link", "/a/b")
		},
		"replaced-by-a-renamed-link": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, fs.Symlink("/a/b", "second"))
			require.NoError(t, fs.Rename("second", "folder/link"))
		},
		"replaced-by-a-renamed-file": func(t *testing.T, fs billy.Filesystem) {
			file, err := fs.TempFile("", "new")
			require.NoError(t, err)
			require.NoError(t, file.Close())
			require.NoError(t, fs.Rename(file.Name(), "folder/link"))
			require.NoError(t, os.Remove(filepath.Join(fs.Root(), "folder", "link")))
		},
		"replaced-by-a-new-link": func(t *testing.T, fs billy.Filesystem) {
			require.NoError(t, os.Remove(filepath.Join(fs.Root(), "folder", "link")))
			require.NoError(t, fs.Symlink("/a/b", "folder/link"))
		},
	} {
		for _, view := range []string{"files", "go-git"} {
			t.Run(name+"/"+view, func(t *testing.T) {
				files, goGit := bothViews(t)
				require.NoError(t, goGit.Symlink("/a//b", "folder/link"))
				requireLink(t, goGit, "folder", "link", "/a//b")

				takeAway(t, map[string]billy.Filesystem{"files": files, "go-git": goGit}[view])
				link := filepath.Join(files.Root(), "folder", "link")
				if _, err := os.Lstat(link); err != nil {
					require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
					require.NoError(t, os.Symlink(filepath.Join(files.Root(), "a", "b"), link))
				}
				requireLink(t, goGit, "folder", "link", "/a/b")
			})
		}
	}
}

// A call that fails changes nothing, and a file that is opened by the name of a link is the file
// that the link leads to.
func TestTextOfALinkThatStaysIsKept(t *testing.T) {
	files, goGit := bothViews(t)
	require.NoError(t, goGit.Symlink("/folder//file.txt", "folder/link"))
	for _, fs := range []billy.Filesystem{files, goGit} {
		require.ErrorIs(t, fs.Symlink("/other//file.txt", "folder/link"), os.ErrExist)
		require.Error(t, fs.Remove("folder"))
		require.Error(t, fs.Rename("nothing-there", "folder/link"))
		require.NoError(t, util.WriteFile(fs, "folder/link", []byte("content"), 0o644))
		requireLink(t, goGit, "folder", "link", "/folder//file.txt")
		requireLink(t, goGit, "/folder/.", "link", "/folder//file.txt")
	}
	content, err := util.ReadFile(files, "folder/file.txt")
	require.NoError(t, err)
	require.Equal(t, "content", string(content))
}

func TestTextOfALinkBelowAFolder(t *testing.T) {
	files, goGit := bothViews(t)
	below, err := goGit.Chroot("below")
	require.NoError(t, err)
	require.NoError(t, below.Symlink("/a//b", "folder/link"))
	again, err := goGit.Chroot("below")
	require.NoError(t, err)
	for _, fs := range []billy.Filesystem{below, again} {
		requireLink(t, fs, "folder", "link", "/a//b")
	}
	// An absolute target starts at the root of a view, so this text is right for one root only.
	requireLink(t, goGit, "below/folder", "link", "/below/a/b")

	filesBelow, err := files.Chroot("below")
	require.NoError(t, err)
	requireLink(t, filesBelow, "folder", "link", "/a/b")
	require.NoError(t, filesBelow.Remove("folder/link"))
	require.NoError(t, filesBelow.Symlink("/a/b", "folder/link"))
	requireLink(t, below, "folder", "link", "/a/b")
}

func TestLinksAreMadeAndReadAtTheSameTime(t *testing.T) {
	files, goGit := bothViews(t)
	var wg sync.WaitGroup
	errs := make([]error, 20)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			link := fmt.Sprintf("folder/link%d", i)
			if errs[i] = goGit.Symlink("/a//b", link); errs[i] != nil {
				return
			}
			text, err := goGit.Readlink(link)
			if err == nil && text != "/a//b" {
				err = fmt.Errorf("the text is %q", text)
			}
			if err == nil {
				err = files.Remove(link)
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}

func TestCapabilitiesForGoGitAreThoseOfTheFiles(t *testing.T) {
	files, goGit := bothViews(t)
	require.Equal(t, billy.Capabilities(files), billy.Capabilities(goGit))
	require.Equal(t, billy.ReadCapability, billy.Capabilities(linkTextFS{Filesystem: readOnly{files}}))
}
