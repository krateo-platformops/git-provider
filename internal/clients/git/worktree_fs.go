package git

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
)

// cloneFilesystems returns the filesystems of a clone in dir: the one of its files, and the one of
// its .git folder, which go-git keeps its own data in and which is used as it is. go-git gets the
// files through goGitFiles.
func cloneFilesystems(dir string) (worktree, dotGit billy.Filesystem, err error) {
	disk := osfs.New(dir)
	dotGit, err = disk.Chroot(".git")
	if err != nil {
		return nil, nil, err
	}
	files := linkTextFS{Filesystem: disk, texts: &linkTexts{byPath: map[string]linkText{}}}
	return withLinkLengths(files), dotGit, nil
}

// withLinkLengths returns fs with one difference: the length of a symbolic link is reported as the
// length of its target, as Readlink returns it.
//
// osfs stores an absolute target with the folder of the clone in front. Readlink takes that off
// again, but Lstat and ReadDir report the length of what is stored. go-git hashes a link from its
// length and its target, so the two have to agree.
//
// The result implements billy.Chmod only when fs does.
func withLinkLengths(fs billy.Filesystem) billy.Filesystem {
	wrapped := linkLengthFS{Filesystem: fs}
	if changer, ok := fs.(billy.Chmod); ok {
		return linkLengthChmodFS{linkLengthFS: wrapped, changer: changer}
	}
	return wrapped
}

type linkLengthFS struct {
	billy.Filesystem
}

type linkLengthChmodFS struct {
	linkLengthFS
	changer billy.Chmod
}

var (
	_ billy.Filesystem = linkLengthFS{}
	_ billy.Capable    = linkLengthFS{}
	_ billy.Filesystem = linkLengthChmodFS{}
	_ billy.Capable    = linkLengthChmodFS{}
	_ billy.Chmod      = linkLengthChmodFS{}
)

func (fs linkLengthFS) Lstat(filename string) (os.FileInfo, error) {
	info, err := fs.Filesystem.Lstat(filename)
	if err != nil {
		return nil, err
	}
	return fs.withLength(filename, info), nil
}

func (fs linkLengthFS) ReadDir(path string) ([]os.FileInfo, error) {
	entries, err := fs.Filesystem.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		entries[i] = fs.withLength(fs.Join(path, entry.Name()), entry)
	}
	return entries, nil
}

func (fs linkLengthFS) Chroot(path string) (billy.Filesystem, error) {
	inner, err := fs.Filesystem.Chroot(path)
	if err != nil {
		return nil, err
	}
	return withLinkLengths(inner), nil
}

// Capabilities are those of the inner filesystem. billy.Capabilities also answers for one that does
// not implement billy.Capable, so implementing it here changes no answer.
func (fs linkLengthFS) Capabilities() billy.Capability {
	return billy.Capabilities(fs.Filesystem)
}

func (fs linkLengthChmodFS) Chmod(name string, mode os.FileMode) error {
	return fs.changer.Chmod(name, mode)
}

// withLength returns info of filename, with the length of the target when it is a link. A link that
// cannot be read keeps the info it has.
func (fs linkLengthFS) withLength(filename string, info os.FileInfo) os.FileInfo {
	if info.Mode()&os.ModeSymlink == 0 {
		return info
	}
	target, err := fs.Readlink(filename)
	if err != nil || int64(len(target)) == info.Size() {
		return info
	}
	return linkInfo{FileInfo: info, size: int64(len(target))}
}

type linkInfo struct {
	os.FileInfo
	size int64
}

func (i linkInfo) Size() int64 { return i.size }

// goGitFiles returns go-git's view of files, which cloneFilesystems made. It differs in one thing:
// the text of a symbolic link that go-git made is reported as it was written, and its length as well.
//
// osfs cleans an absolute target when it stores it: /a//b becomes /a/b. go-git compares and commits
// what Readlink returns, so for go-git such a link would be a changed one. Everything else uses
// files, which always reports the target that is stored.
func goGitFiles(files billy.Filesystem) billy.Filesystem {
	if view, ok := files.(interface{ forGoGit() billy.Filesystem }); ok {
		return view.forGoGit()
	}
	return files
}

func (fs linkLengthFS) forGoGit() billy.Filesystem {
	return withLinkLengths(goGitFiles(fs.Filesystem))
}

// linkTextFS is a view of the files of a clone, on top of osfs. All views of a clone share texts: a
// link that one of them removes, renames or replaces is forgotten for all. Opening or creating a
// file never replaces a link, it follows the link.
type linkTextFS struct {
	billy.Filesystem
	texts *linkTexts
	// written: this view keeps the text of the links it makes, and reports it. Only go-git's does.
	written bool
}

// linkTexts are the texts of links as they were written. They are kept in memory, for one clone.
type linkTexts struct {
	// A clone is used by one goroutine today. The lock keeps a change and its record together if
	// that ever changes.
	mu     sync.Mutex
	byPath map[string]linkText
}

type linkText struct {
	written string
	// stored is the text on the disk, as the link was made.
	stored string
	// root is the root of the view that made the link: an absolute target starts there.
	root string
}

var (
	_ billy.Filesystem = linkTextFS{}
	_ billy.Capable    = linkTextFS{}
	_ billy.Chmod      = linkTextFS{}
)

// drop forgets the link at path, and every link below it. The caller holds the lock.
func (t *linkTexts) drop(path string) {
	maps.DeleteFunc(t.byPath, func(p string, _ linkText) bool {
		return p == path || strings.HasPrefix(p, path+string(filepath.Separator))
	})
}

func (fs linkTextFS) forGoGit() billy.Filesystem {
	fs.written = true
	return fs
}

// path is where filename is on the disk, the same for every way to write it and for every view: it
// is clean, and the links in its folder are followed.
func (fs linkTextFS) path(filename string) string {
	path := fs.Join(fs.Root(), filename)
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return path
}

func (fs linkTextFS) Symlink(target, link string) error {
	fs.texts.mu.Lock()
	defer fs.texts.mu.Unlock()
	if err := fs.Filesystem.Symlink(target, link); err != nil {
		return err
	}
	made := fs.path(link)
	fs.texts.drop(made)
	if !fs.written {
		return nil
	}
	// A link that cannot be read back is made all the same. It is reported as it is stored.
	if stored, err := os.Readlink(made); err == nil {
		fs.texts.byPath[made] = linkText{written: target, stored: stored, root: fs.Root()}
	}
	return nil
}

// Readlink returns the written text only while the text on the disk is the one that was stored for
// it: the files can also be changed without a view. A view with another root reports the target
// from its own root.
func (fs linkTextFS) Readlink(link string) (string, error) {
	if !fs.written {
		return fs.Filesystem.Readlink(link)
	}
	fs.texts.mu.Lock()
	defer fs.texts.mu.Unlock()
	read, err := fs.Filesystem.Readlink(link)
	if err != nil {
		return "", err
	}
	path := fs.path(link)
	text, ok := fs.texts.byPath[path]
	if !ok || text.root != fs.Root() {
		return read, nil
	}
	if stored, err := os.Readlink(path); err != nil || stored != text.stored {
		return read, nil
	}
	return text.written, nil
}

func (fs linkTextFS) Remove(filename string) error {
	fs.texts.mu.Lock()
	defer fs.texts.mu.Unlock()
	removed := fs.path(filename)
	if err := fs.Filesystem.Remove(filename); err != nil {
		return err
	}
	fs.texts.drop(removed)
	return nil
}

// Rename forgets both paths: a link that is renamed is reported as it is stored.
func (fs linkTextFS) Rename(from, to string) error {
	fs.texts.mu.Lock()
	defer fs.texts.mu.Unlock()
	source := fs.path(from)
	if err := fs.Filesystem.Rename(from, to); err != nil {
		return err
	}
	fs.texts.drop(source)
	fs.texts.drop(fs.path(to))
	return nil
}

func (fs linkTextFS) Chroot(path string) (billy.Filesystem, error) {
	inner, err := fs.Filesystem.Chroot(path)
	if err != nil {
		return nil, err
	}
	return linkTextFS{Filesystem: inner, texts: fs.texts, written: fs.written}, nil
}

func (fs linkTextFS) Capabilities() billy.Capability {
	return billy.Capabilities(fs.Filesystem)
}

func (fs linkTextFS) Chmod(name string, mode os.FileMode) error {
	changer, ok := fs.Filesystem.(billy.Chmod)
	if !ok {
		return billy.ErrNotSupported
	}
	return changer.Chmod(name, mode)
}
