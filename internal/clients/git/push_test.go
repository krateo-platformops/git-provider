package git

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

func TestPushArrives(t *testing.T) {
	for name, branchArg := range map[string]string{"with a branch": "main", "without a branch": ""} {
		t.Run(name, func(t *testing.T) {
			origin := gittest.NewRepo(t, "main")
			origin.Commit("seed")
			srv := gittest.Serve(t, origin)

			repo, err := Clone(context.Background(), CloneOptions{URL: srv.URL, Branch: "main", HomeDir: t.TempDir()})
			require.NoError(t, err)
			defer repo.Cleanup()

			f, err := repo.FS().Create("added.txt")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			hash, err := repo.Commit(".", "add a file", &IndexOptions{})
			require.NoError(t, err)

			require.NoError(t, repo.Push(context.Background(), "origin", branchArg, false))

			require.Equal(t, hash.String(), origin.Head())
		})
	}
}
