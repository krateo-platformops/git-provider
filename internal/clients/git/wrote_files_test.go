package git

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// One read of the history answers for every file, each on its own.
func TestWroteFiles(t *testing.T) {
	origin := gittest.NewRepo(t, "main")
	origin.Commit("seed")
	origin.WriteFile("others.txt", "a", "a person")
	origin.WriteFile("mine.txt", "a", "own")
	origin.WriteFile("folder/mine.txt", "a", "own")
	origin.WriteFile("edited.txt", "a", "own")
	origin.WriteFile("edited.txt", "b", "a person")
	origin.WriteFile("mine.txt", "b", "own")
	origin.WriteFile("latest.txt", "a", "a person")

	repo, err := Clone(context.Background(), CloneOptions{URL: origin.URL, Branch: "main", HomeDir: t.TempDir()})
	require.NoError(t, err)
	defer repo.Cleanup()

	files := []string{"/others.txt", "/mine.txt", "/folder/mine.txt", "/edited.txt", "/latest.txt", "/absent.txt", "/mine.txt/below"}
	asked := 0
	wrote, err := repo.WroteFiles(files, func(message string) bool {
		asked++
		return strings.TrimSpace(message) == "own"
	})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"/mine.txt": true, "/folder/mine.txt": true}, wrote)
	require.Equal(t, 8, asked, "each commit is looked at once")
}
