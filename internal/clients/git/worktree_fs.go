package git

import (
	"os"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
)

// cloneFilesystems returns the filesystems of a clone in dir: the one of its files, and the one of
// its .git folder, which go-git keeps its own data in and which is used as it is.
func cloneFilesystems(dir string) (worktree, dotGit billy.Filesystem, err error) {
	disk := osfs.New(dir)
	dotGit, err = disk.Chroot(".git")
	if err != nil {
		return nil, nil, err
	}
	return withLinkLengths(disk), dotGit, nil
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
