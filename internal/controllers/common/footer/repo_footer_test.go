package footer

import "testing"

func TestRepoCommitFooter(t *testing.T) {
	f, err := RepoCommitFooter("team-a", "template")
	if err != nil {
		t.Fatal(err)
	}
	for name, message := range map[string]string{
		"alone":                 f,
		"after a message":       "first commit\n\n" + f,
		"with a newline at end": "first commit\n\n" + f + "\n",
	} {
		namespace, n, err := ParseRepoCommitFooter(message)
		if err != nil || namespace != "team-a" || n != "template" {
			t.Errorf("%s: got %q %q %v", name, namespace, n, err)
		}
	}
	for name, message := range map[string]string{
		"no footer":              "first commit",
		"text after the footer":  "first commit\n\n" + f + "\n\n* another commit",
		"a LocalResource footer": `Managed by git-provider LocalResource: {"namespace":"team-a","name":"template"}`,
	} {
		if _, _, err := ParseRepoCommitFooter(message); err == nil {
			t.Errorf("%s: read as a Repo footer", name)
		}
	}
}
