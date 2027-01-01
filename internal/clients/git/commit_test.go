package git

import (
	"context"
	"errors"
	"testing"

	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"
	"github.com/krateo-platformops/plumbing/ptr"
	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

var errNoSpace = errors.New("no space left on device")

// noCommitStorer fails when a commit object is written, and only then.
type noCommitStorer struct{ storage.Storer }

func (s noCommitStorer) SetEncodedObject(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	if obj.Type() == plumbing.CommitObject {
		return plumbing.ZeroHash, errNoSpace
	}
	return s.Storer.SetEncodedObject(obj)
}

// A commit that fails is an error, not a target that needs no commit.
func TestCommitFailureIsReported(t *testing.T) {
	origin := gittest.NewRepo(t, "main")
	seed := origin.Commit("seed")

	repo, err := Clone(context.Background(), CloneOptions{URL: origin.URL, Branch: "main", HomeDir: t.TempDir()})
	require.NoError(t, err)
	defer repo.Cleanup()
	require.NoError(t, util.WriteFile(repo.FS(), "added.txt", []byte("a"), 0o644))
	repo.repo, err = git.Open(noCommitStorer{repo.storer}, repo.fs)
	require.NoError(t, err)

	_, err = repo.Commit(".", "add a file", &IndexOptions{})

	require.ErrorIs(t, err, errNoSpace)
	require.NotErrorIs(t, err, NoErrAlreadyUpToDate)
	head, err := repo.GetLatestCommit("main")
	require.NoError(t, err)
	require.Equal(t, seed, head)
}

func TestCommitWithNothingChanged(t *testing.T) {
	cases := map[string]CloneOptions{
		"on an existing branch": {Branch: "main"},
		// The status of the worktree is not asked on a new branch: go-git refuses the empty commit.
		"on a new branch made from another one": {Branch: "new", AlternativeBranch: ptr.To("main")},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			origin := gittest.NewRepo(t, "main")
			origin.Commit("seed")
			opts.URL, opts.HomeDir = origin.URL, t.TempDir()

			repo, err := Clone(context.Background(), opts)
			require.NoError(t, err)
			defer repo.Cleanup()
			require.Equal(t, opts.Branch != "main", repo.IsNewBranch())

			_, err = repo.Commit(".", "nothing", &IndexOptions{})

			// The controllers compare with ==.
			require.True(t, err == NoErrAlreadyUpToDate, "got %v", err)
		})
	}
}
