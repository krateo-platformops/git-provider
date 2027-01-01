package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// The helpers below change what a remote holds the way a person does when a target repository is
// rewritten, recreated or loses its branch. They run the git binary on the repository's directory,
// which the package already needs to serve it: go-git cannot make an orphan branch.

func (r *Repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{
		"-C", r.URL,
		"-c", "user.name=gittest", "-c", "user.email=gittest@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// startOrphan leaves the current branch for a new one with no history and an empty tree.
func (r *Repo) startOrphan(name string) {
	r.t.Helper()
	r.git("checkout", "-q", "--orphan", name)
	r.git("rm", "-rfq", "--ignore-unmatch", ".")
}

// commitFile commits a new file on the current branch and returns the commit.
func (r *Repo) commitFile(message string) string {
	r.t.Helper()
	r.commits++
	name := "file-" + strconv.Itoa(r.commits) + ".txt"
	if err := os.WriteFile(filepath.Join(r.URL, name), []byte(message), 0o600); err != nil {
		r.t.Fatalf("writing %s: %v", name, err)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", message)
	return r.git("rev-parse", "HEAD")
}

// Rewrite replaces the history of the branch with one new commit that has no parent, the way a
// force-push of a fresh root does. Every earlier commit stops being reachable from the branch.
// It returns the new commit.
func (r *Repo) Rewrite(message string) string {
	r.t.Helper()
	r.startOrphan("gittest-rewrite")
	hash := r.commitFile(message)
	r.git("branch", "-M", r.branch)
	return hash
}

// DeleteBranch removes the branch. The repository keeps another branch, so it is not empty: a
// client asking for the branch is told there is no such ref, which is what a deleted branch
// answers, and not that the repository has nothing in it.
func (r *Repo) DeleteBranch() {
	r.t.Helper()
	r.startOrphan("gittest-parked")
	r.commitFile("parked")
	r.git("branch", "-D", r.branch)
}

// RecreateBranch makes the branch again after DeleteBranch, with a new history of one commit, and
// removes the branch DeleteBranch left behind. It returns the new commit.
func (r *Repo) RecreateBranch(message string) string {
	r.t.Helper()
	r.startOrphan(r.branch)
	hash := r.commitFile(message)
	r.git("branch", "-D", "gittest-parked")
	return hash
}

// CreateBranch makes the branch at the head of the branch from and returns that commit.
func (r *Repo) CreateBranch(from string) string {
	r.t.Helper()
	r.git("branch", r.branch, from)
	return r.Head()
}

// HasBranch reports whether the branch exists.
func (r *Repo) HasBranch() bool {
	r.t.Helper()
	cmd := exec.Command("git", "-C", r.URL, "rev-parse", "--verify", "--quiet", "refs/heads/"+r.branch)
	return cmd.Run() == nil
}

// Head is the commit the branch points at, or "" when there is no such branch.
func (r *Repo) Head() string {
	r.t.Helper()
	if !r.HasBranch() {
		return ""
	}
	return r.git("rev-parse", r.branch)
}

// Reachable reports whether commit is in the history of the branch.
func (r *Repo) Reachable(commit string) bool {
	r.t.Helper()
	if !r.HasBranch() {
		return false
	}
	for _, c := range strings.Fields(r.git("rev-list", r.branch)) {
		if c == commit {
			return true
		}
	}
	return false
}

// Messages are the messages of every commit reachable from the branch, newest first, and none when
// there is no such branch. A commit's message ends where the next one starts, which is marked with
// a NUL byte.
func (r *Repo) Messages() []string {
	r.t.Helper()
	if !r.HasBranch() {
		return nil
	}
	out := r.git("log", "--format=%B%x00", r.branch)
	var msgs []string
	for _, m := range strings.Split(out, "\x00") {
		if m = strings.TrimSpace(m); m != "" {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

// OnBranch is the same repository seen through another branch: Head, HasBranch, Reachable,
// Messages, Rewrite and the other helpers then act on that branch.
func (r *Repo) OnBranch(name string) *Repo {
	c := *r
	c.branch = name
	return &c
}

// Delete removes the named branch, which must not be the checked-out one, the way a merged pull
// request does.
func (r *Repo) Delete(name string) {
	r.t.Helper()
	r.git("branch", "-D", name)
}

// Merge merges the named branch into the branch with a merge commit and returns the new head.
func (r *Repo) Merge(from string) string {
	r.t.Helper()
	r.git("checkout", "-q", r.branch)
	r.git("merge", "-q", "--no-ff", "-m", "Merge "+from, from)
	return r.Head()
}

// SquashMerge merges the named branch into the branch as one new commit, as a squash merge does:
// its message is made of the messages of the commits it replaces, so whatever those carried in
// their messages survives. It returns the new head.
func (r *Repo) SquashMerge(from string) string {
	r.t.Helper()
	r.git("checkout", "-q", r.branch)
	messages := r.git("log", "--reverse", "--format=* %B", r.branch+".."+from)
	r.git("merge", "-q", "--squash", from)
	r.git("commit", "-q", "-m", "Squash "+from+"\n\n"+messages)
	return r.Head()
}

// Contains reports whether any file on the branch contains text.
func (r *Repo) Contains(text string) bool {
	r.t.Helper()
	if !r.HasBranch() {
		return false
	}
	cmd := exec.Command("git", "-C", r.URL, "grep", "-q", "-F", "-e", text, "refs/heads/"+r.branch)
	return cmd.Run() == nil
}
