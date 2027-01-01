package repo

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/go-git/go-billy/v5"

	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/footer"
	"github.com/krateoplatformops/git-provider/internal/tools/copier"
	"github.com/krateoplatformops/git-provider/internal/tools/localfs"
)

// With override false an update replaces the files this Repo wrote and leaves every other file as
// it is. A file is its own when what it holds now, content and mode, was put there by one of its
// commits, which the footer of the commit tells.

// maxKeptFiles is how many files the status names.
const maxKeptFiles = 20

// updateOwnFiles renders the source aside, exactly as a copy to the target would, and writes to
// the target the files that are not there and those that differ and are this Repo's own. It returns
// the others that differ, nil for none.
func updateOwnFiles(cr *repov1alpha1.Repo, toRepo *git.Repo, from billy.Filesystem, toPath string, opts []copier.Option) (*repov1alpha1.KeptFiles, error) {
	// On disk, as the clones are: a source can be large.
	rendered, err := localfs.NewLocalFS(homeDir)
	if err != nil {
		return nil, err
	}
	defer rendered.Cleanup()

	co, err := copier.NewCopier(from, rendered, opts...)
	if err != nil {
		return nil, fmt.Errorf("unable to create copier: %w", err)
	}
	if err := co.Copy(true); err != nil {
		return nil, err
	}

	// The copy checked the paths where it rendered them. The target can hold other folders and
	// links, so each path is checked there as well, before anything is read or written.
	target := toRepo.FS()
	root, err := co.TargetPath()
	if err != nil {
		return nil, err
	}
	root = path.Clean("/" + root)
	if err := copier.CheckPath(target, root); err != nil {
		return nil, fmt.Errorf("toRepo.path %q: %w", toPath, err)
	}

	var write, differ, kept []string
	var compare func(dir string, inTheWay bool) error
	// inTheWay: a link or a file is where the source has the folder dir, so nothing is written there.
	compare = func(dir string, inTheWay bool) error {
		entries, err := rendered.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			file := path.Join(dir, entry.Name())
			var existing os.FileInfo
			taken := inTheWay
			if !taken {
				if existing, taken, err = inTarget(target, file); err != nil {
					return err
				}
			}
			if entry.IsDir() {
				// toRepo.path itself may go through a link.
				if existing != nil && !existing.IsDir() && !contains(file, root) {
					taken = true
				}
				if err := compare(file, taken); err != nil {
					return err
				}
				continue
			}
			switch {
			case taken || existing != nil && !existing.Mode().IsRegular():
				kept = append(kept, file)
			case existing == nil:
				write = append(write, file)
			case existing.Size() != entry.Size() || !copier.SameMode(existing.Mode(), entry.Mode()):
				differ = append(differ, file)
			default:
				same, err := sameContent(rendered, target, file)
				if err != nil {
					return err
				}
				if !same {
					differ = append(differ, file)
				}
			}
		}
		return nil
	}
	if err := compare("/", false); err != nil {
		return nil, err
	}

	wrote, err := toRepo.WroteFiles(differ, func(message string) bool {
		namespace, name, err := footer.ParseRepoCommitFooter(message)
		return err == nil && namespace == cr.GetNamespace() && name == cr.GetName()
	})
	if err != nil {
		return nil, err
	}
	for _, file := range differ {
		if wrote[file] {
			write = append(write, file)
		} else {
			kept = append(kept, file)
		}
	}

	for _, file := range write {
		content, err := copier.ReadFile(rendered, file)
		if err != nil {
			return nil, err
		}
		info, err := rendered.Lstat(file)
		if err != nil {
			return nil, fmt.Errorf("unable to check the mode of %s: %w", file, err)
		}
		if err := copier.WriteSourceFile(target, file, content, info.Mode()); err != nil {
			return nil, err
		}
	}
	return keptFiles(kept), nil
}

// inTarget is what the target has at file, nil for nothing. taken means that the path leads out of
// the repository, or through links without end: the target has something there that is not a file.
func inTarget(target billy.Filesystem, file string) (existing os.FileInfo, taken bool, err error) {
	err = copier.CheckPath(target, file)
	if errors.Is(err, copier.ErrOutside) || errors.Is(err, copier.ErrLinks) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot write %s: %w", file, err)
	}
	existing, err = target.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("unable to check %s in the target: %w", file, err)
	}
	return existing, false, nil
}

// contains reports whether file is the folder dir or in it. Both are clean paths that start with /.
func contains(dir, file string) bool {
	return file == dir || strings.HasPrefix(file, strings.TrimSuffix(dir, "/")+"/")
}

func sameContent(a, b billy.Filesystem, file string) (bool, error) {
	inA, err := copier.ReadFile(a, file)
	if err != nil {
		return false, err
	}
	inB, err := copier.ReadFile(b, file)
	if err != nil {
		return false, err
	}
	return bytes.Equal(inA, inB), nil
}

// keptFiles is files as the status shows them: the number of all, and the first ones by name.
func keptFiles(files []string) *repov1alpha1.KeptFiles {
	if len(files) == 0 {
		return nil
	}
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = strings.TrimPrefix(file, "/")
	}
	sort.Strings(names)
	return &repov1alpha1.KeptFiles{Count: len(names), Files: names[:min(len(names), maxKeptFiles)]}
}
