package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The helpers below read and change single files of the branch, as a person does. A push leaves
// the checked-out directory behind, so they bring it to the branch first.

func (r *Repo) atHead() {
	r.t.Helper()
	r.git("checkout", "-q", "-f", r.branch)
	r.git("reset", "-q", "--hard")
}

// WriteFile commits content as the file name on the branch and returns the commit.
func (r *Repo) WriteFile(name, content, message string) string {
	r.t.Helper()
	r.atHead()
	file := filepath.Join(r.URL, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		r.t.Fatalf("making the folder of %s: %v", name, err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		r.t.Fatalf("writing %s: %v", name, err)
	}
	r.git("add", "--", name)
	r.git("commit", "-q", "-m", message)
	return r.Head()
}

// SetExecutable commits the mode of the file name, 100755 or 100644, and returns the commit.
func (r *Repo) SetExecutable(name string, executable bool, message string) string {
	r.t.Helper()
	r.atHead()
	flag := "--chmod=-x"
	if executable {
		flag = "--chmod=+x"
	}
	r.git("update-index", flag, "--", name)
	r.git("commit", "-q", "-m", message)
	return r.Head()
}

// Mode is the mode the head of the branch records for the file name, and "" when it is not there.
func (r *Repo) Mode(name string) string {
	r.t.Helper()
	mode, _, _ := strings.Cut(r.git("ls-tree", "refs/heads/"+r.branch, "--", name), " ")
	return mode
}

// ReplaceByLink commits a symbolic link to target in place of the file or folder name.
func (r *Repo) ReplaceByLink(name, target, message string) string {
	r.t.Helper()
	r.atHead()
	r.git("rm", "-q", "-r", "--", name)
	file := filepath.Join(r.URL, name)
	if err := os.RemoveAll(file); err != nil {
		r.t.Fatalf("removing %s: %v", name, err)
	}
	if err := os.Symlink(target, file); err != nil {
		r.t.Fatalf("linking %s: %v", name, err)
	}
	r.git("add", "--", name)
	r.git("commit", "-q", "-m", message)
	return r.Head()
}

// RemoveFile commits the removal of the file name from the branch.
func (r *Repo) RemoveFile(name, message string) string {
	r.t.Helper()
	r.atHead()
	r.git("rm", "-q", "--", name)
	r.git("commit", "-q", "-m", message)
	return r.Head()
}

// File is the content of the file name at the head of the branch, and whether it is there.
func (r *Repo) File(name string) (string, bool) {
	r.t.Helper()
	out, err := exec.Command("git", "-C", r.URL, "cat-file", "blob", "refs/heads/"+r.branch+":"+name).Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}
