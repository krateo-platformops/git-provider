package localresource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	"github.com/krateo-platformops/plumbing/ptr"
	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"

	localResourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/footer"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/ratelimitkey"
	"github.com/krateoplatformops/git-provider/internal/tools/copier"
)

// With override false an update replaces what this resource wrote and nothing else. A file is its
// own when what it holds now was put there by one of its commits. The footer of a commit names the
// resource and not the file, so the history of the branch is where that is read.

// foreignFileError is an update that would replace content this resource did not write. Its text
// goes to the status. It names the file as rendered: the placeholders are plain values in the spec
// of the same object, never read from a Secret. It leaves out the URL, which can hold a login.
type foreignFileError struct {
	file, branch string
}

func (e *foreignFileError) Error() string {
	return fmt.Sprintf(
		"%s on branch %s of the target repository holds content that this resource did not write, so it is left as it is. "+
			"To have it written, remove or rename that file on the branch, or set spec.fromResource.fileName to a free name, "+
			"or set spec.override to true to replace it.",
		e.file, e.branch)
}

// updateOwnFiles renders the source aside, exactly as a copy to the target would, and writes to the
// target only the files that differ. It refuses, with a *foreignFileError, a file that differs and
// that this resource did not write.
func updateOwnFiles(cr *localResourcev1alpha1.LocalResource, toRepo *git.Repo, from billy.Filesystem, toPath string, opts []copier.Option) error {
	rendered := memfs.New()
	co, err := copier.NewCopier(from, rendered, opts...)
	if err != nil {
		return fmt.Errorf("unable to create copier: %w", err)
	}
	if err := co.Copy(true); err != nil {
		return err
	}

	own := func(message string) bool {
		namespace, name, _, err := footer.ParseLocalResourceCommitFooter(message)
		return err == nil && namespace == cr.GetNamespace() && name == cr.GetName()
	}
	target := toRepo.FS()

	var write func(dir string) error
	write = func(dir string) error {
		entries, err := rendered.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			file := path.Join(dir, entry.Name())
			if entry.IsDir() {
				if err := write(file); err != nil {
					return err
				}
				continue
			}
			content, err := readFile(rendered, file)
			if err != nil {
				return err
			}
			// The copy above checked the paths where it rendered them. The target can hold other
			// folders and links, so they are checked there as well, before anything is read or written.
			if err := copier.CheckPath(target, file); err != nil {
				return fmt.Errorf("cannot write the file of spec.fromResource: %w", err)
			}
			existing, err := target.Lstat(file)
			switch {
			case errors.Is(err, os.ErrNotExist):
			case err != nil:
				return fmt.Errorf("unable to check %s in the target: %w", file, err)
			default:
				regular := existing.Mode().IsRegular()
				if regular {
					current, err := readFile(target, file)
					if err != nil {
						return err
					}
					if bytes.Equal(current, content) {
						continue
					}
				}
				wrote := false
				if regular {
					if wrote, err = toRepo.WroteFile(file, own); err != nil {
						return err
					}
				}
				if !wrote {
					return &foreignFileError{file: strings.TrimPrefix(file, "/"), branch: cr.Spec.ToRepo.Branch}
				}
			}
			if err := writeFile(target, file, content, entry.Mode()); err != nil {
				return err
			}
		}
		return nil
	}
	return write("/")
}

func readFile(fs billy.Filesystem, file string) ([]byte, error) {
	f, err := fs.Open(file)
	if err != nil {
		return nil, fmt.Errorf("unable to open %s: %w", file, err)
	}
	defer f.Close()
	return io.ReadAll(f)
}

// writeFile replaces the content of file, keeping the mode of a file that is there.
func writeFile(fs billy.Filesystem, file string, content []byte, mode os.FileMode) error {
	if err := fs.MkdirAll(path.Dir(file), 0o755); err != nil {
		return fmt.Errorf("unable to create the folder of %s: %w", file, err)
	}
	f, err := fs.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return fmt.Errorf("unable to open %s: %w", file, err)
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Close())
}

// refuse sets what a refused update looks like and returns it as the error.
func (e *external) refuse(cr *localResourcev1alpha1.LocalResource, refused *localResourcev1alpha1.RefusedWrite) error {
	err := errors.New(refused.Message)
	cr.Status.SetConditions(blockedUntilSpecChange(refused.Message), commonv1.ReconcileError(err))
	if meta.WasDeleted(cr) {
		cr.Status.SetConditions(commonv1.Deleting())
	}
	return err
}

// standingRefusal is the recorded refusal when it still holds: the same source, nothing in the
// spec that would now allow the write, and the same head of the branch. The head is read by
// listing the references of the remote, which downloads nothing.
func (e *external) standingRefusal(ctx context.Context, cr *localResourcev1alpha1.LocalResource) (*localResourcev1alpha1.RefusedWrite, error) {
	refused := cr.Status.Refused
	if why, _ := whyNotRewritten(cr); refused == nil || why != "" || cr.Spec.Override {
		return nil, nil
	}
	// A source that cannot be read is left to the reading of the history.
	if hash, err := footer.CalculateLocalResourceSpecHash(ctx, cr, e.refs); err != nil || hash != refused.SpecHash {
		return nil, nil
	}
	head, err := git.GetLatestCommitRemote(ratelimitkey.WithRemote(ctx, cr.Spec.ToRepo.Url, cr.Spec.ToRepo.Credentials.SecretRef), git.ListOptions{
		URL:        cr.Spec.ToRepo.Url,
		Auth:       e.cfg.ToRepoCreds.Transport,
		Insecure:   e.cfg.Insecure,
		Branch:     cr.Spec.ToRepo.Branch,
		GitCookies: e.cfg.ToRepoCreds.Cookie,
		HomeDir:    e.cfg.HomeDir,
	})
	if err != nil && !errors.Is(err, git.ErrBranchNotFound) {
		return nil, err
	}
	// No head means the branch does not exist, as when the refusal found none.
	if ptr.Deref(head, "") != refused.Commit {
		return nil, nil
	}
	return refused, nil
}
