package git

import (
	"context"
	"net/http"
	"testing"

	"github.com/krateo-platformops/plumbing/ptr"
	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A branch that Clone made and that got no commit, pushed after another writer did something or
// nothing to it.
func TestPushNewBranch(t *testing.T) {
	for name, tc := range map[string]struct {
		// meanwhile gets the branch as the remote has it, and returns its head.
		meanwhile func(remote *gittest.Repo) string
		created   bool
		failure   string
	}{
		"nobody made it": {created: true},
		"made at the same commit": {
			meanwhile: func(remote *gittest.Repo) string { return remote.CreateBranch("main") },
		},
		"made with another commit": {
			meanwhile: func(remote *gittest.Repo) string {
				remote.CreateBranch("main")
				return remote.WriteFile("other.txt", "other", "another writer")
			},
			failure: "non-fast-forward",
		},
	} {
		t.Run(name, func(t *testing.T) {
			origin := gittest.NewRepo(t, "main")
			want := origin.Commit("seed")
			srv := gittest.Serve(t, origin)
			repo, err := Clone(context.Background(), CloneOptions{
				URL: srv.URL, Branch: "new", AlternativeBranch: ptr.To("main"), HomeDir: t.TempDir(),
			})
			require.NoError(t, err)
			defer repo.Cleanup()
			remote := origin.OnBranch("new")
			require.False(t, remote.HasBranch())
			if tc.meanwhile != nil {
				want = tc.meanwhile(remote)
			}

			created, err := repo.PushNewBranch(context.Background(), "origin", false)

			if tc.failure == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.failure)
			}
			require.Equal(t, tc.created, created)
			require.Equal(t, want, remote.Head())
		})
	}
}

func TestPushNewBranchLeavesAnExistingBranchAlone(t *testing.T) {
	origin := gittest.NewRepo(t, "main")
	origin.Commit("seed")
	srv := gittest.Serve(t, origin)
	repo, err := Clone(context.Background(), CloneOptions{URL: srv.URL, Branch: "main", HomeDir: t.TempDir()})
	require.NoError(t, err)
	defer repo.Cleanup()
	srv.Refuse(http.StatusInternalServerError, nil, gittest.AllSteps...)

	created, err := repo.PushNewBranch(context.Background(), "origin", false)

	require.NoError(t, err, "nothing is sent")
	require.False(t, created)
	// The control: a push would have failed.
	require.Error(t, repo.Push(context.Background(), "origin", "main", false))
}
