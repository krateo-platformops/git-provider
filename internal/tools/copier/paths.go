package copier

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5"
)

// A clone keeps its own data in a folder named .git: configuration, references, objects. It is not
// content of the repository, and a copy neither takes it from the source nor writes into it.

const gitDir = ".git"

// maxLinks is how many symbolic links one path may go through.
const maxLinks = 40

var (
	// ErrGitDir: a path of the copy is in a folder that git keeps for itself.
	ErrGitDir = errors.New("nothing inside .git is copied or written: git keeps its own data there")
	// ErrOutside: a path of the copy does not stay in the repository.
	ErrOutside = errors.New("the path leads out of the repository")
	// ErrLinks: a path of the copy goes through more than maxLinks symbolic links.
	ErrLinks = errors.New("too many symbolic links")
)

// WithSourceClone says that the source is a clone: the .git at its root is the clone's own data
// and is left out. Any other name .git, in the source or in a path to write, is an error.
func WithSourceClone() Option {
	return func(o *options) {
		o.sourceClone = true
	}
}

// startError says which field of the resource names a path that is refused. path is the one the
// resource gives.
func startError(field, path string, err error) error {
	if errors.Is(err, ErrGitDir) {
		return fmt.Errorf("%s may not be inside .git: %q: %w", field, path, err)
	}
	return fmt.Errorf("%s %q: %w", field, path, err)
}

// checkPath reports whether path may be written in fs. Its errors name no path: a path can hold a
// value from the templating, so the caller decides what to name. A copy names what the resource or
// the source calls it. An update that leaves files of others as they are names the rendered path,
// which is in the target repository in plain text as well; its values never come from a Secret.
func checkPath(fs billy.Filesystem, path string) error {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	var walked []string
	links := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		switch {
		case part == "" || part == ".":
			continue
		case part == "..":
			if len(walked) == 0 {
				return ErrOutside
			}
			walked = walked[:len(walked)-1]
			continue
		case strings.EqualFold(part, gitDir):
			return ErrGitDir
		}

		current := strings.Join(append(walked[:len(walked):len(walked)], part), "/")
		info, err := fs.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			walked = append(walked, part)
			continue
		}
		if err != nil {
			return withoutPath(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			walked = append(walked, part)
			continue
		}

		if links++; links > maxLinks {
			return ErrLinks
		}
		target, err := fs.Readlink(current)
		if err != nil {
			return withoutPath(err)
		}
		if filepath.IsAbs(target) {
			walked = walked[:0]
		}
		parts = append(strings.Split(filepath.ToSlash(target), "/"), parts...)
	}
	return nil
}

// CheckPath is the check that a copy makes before each write, for a caller that writes to a
// repository itself.
func CheckPath(fs billy.Filesystem, path string) error {
	return checkPath(fs, path)
}

func withoutPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	return err
}
