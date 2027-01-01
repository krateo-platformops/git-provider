package git

import (
	"context"
	"errors"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A commit of another file leaves a link that is in the repository as it is, whatever way its
// target is written. The checks of one target are on their own, so each reports for itself.
func TestLinkOfTheRepositoryIsKept(t *testing.T) {
	const link = "folder/link"
	for _, tc := range []struct{ name, target string }{
		{"absolute-clean", "/a/b"},
		{"absolute-double-slash", "/a//b"},
		{"absolute-slash-at-the-end", "/a/"},
		{"absolute-with-parent", "/a/../b"},
		{"absolute-root", "/"},
		{"absolute-one-parent-first", "/../x"},
		{"absolute-many-parents-first", "/../../../../../../../../x"},
		{"relative-clean", "a/b"},
		{"relative-double-slash", "a//b"},
		{"relative-dot-first", "./a"},
		{"relative-slash-at-the-end", "a/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := gittest.NewRepo(t, "main")
			origin.Commit("seed")
			origin.WriteFile("folder/file.txt", "content", "add a file")
			origin.WriteFile(link, "content", "add a second file")
			origin.ReplaceByLink(link, tc.target, "make it a link")
			written, found := origin.File(link)
			require.True(t, found)
			require.Equal(t, tc.target, written, "the repository holds the target as it was written")

			repo, err := Clone(context.Background(), CloneOptions{URL: origin.URL, Branch: "main", HomeDir: t.TempDir()})
			if repo != nil {
				t.Cleanup(func() { _ = repo.Cleanup() })
			}
			// The last step of Clone is the checkout that is checked below. The clone is complete by then.
			if !errors.Is(err, git.ErrUnstagedChanges) {
				require.NoError(t, err)
			}
			t.Logf("clone in %s", repo.FS().Root())

			t.Run("clean", func(t *testing.T) {
				hashEveryFile(t, repo)
				requireClean(t, repo, true)
			})

			t.Run("checkout", func(t *testing.T) {
				hashEveryFile(t, repo)
				require.NoError(t, repo.Branch("main", nil))
			})

			t.Run("kept", func(t *testing.T) {
				before := origin.Head()
				f, err := repo.FS().Create("other.txt")
				require.NoError(t, err)
				_, err = f.Write([]byte("content"))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				hashEveryFile(t, repo)
				hash, err := repo.Commit(".", "add another file", &IndexOptions{})
				require.NoError(t, err)

				wantText, wantEntry := linkIn(t, repo, plumbing.NewHash(before), link)
				haveText, haveEntry := linkIn(t, repo, hash, link)
				require.Equal(t, tc.target, wantText)
				require.Equal(t, wantText, haveText, "the target in the new commit")
				require.Equal(t, wantEntry, haveEntry)
			})
		})
	}
}

// linkIn is the target that commit records for the link, with its entry in the tree.
func linkIn(t *testing.T, repo *Repo, commit plumbing.Hash, link string) (string, fileEntry) {
	t.Helper()
	c, err := repo.repo.CommitObject(commit)
	require.NoError(t, err)
	file, err := c.File(link)
	require.NoError(t, err)
	text, err := file.Contents()
	require.NoError(t, err)
	return text, fileEntry{hash: file.Hash, mode: file.Mode}
}
