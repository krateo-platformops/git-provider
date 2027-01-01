package copier

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/go-git/go-billy/v5"
)

// The functions below are for a caller that reads and writes single files of a repository itself.

// ReadFile is the content of file.
func ReadFile(fs billy.Filesystem, file string) ([]byte, error) {
	f, err := fs.Open(file)
	if err != nil {
		return nil, fmt.Errorf("unable to open %s: %w", file, err)
	}
	defer f.Close()
	return io.ReadAll(f)
}

// A repository records one thing about the mode of a file: whether it is executable, 100755, or
// not, 100644. Git reads that from the permission of the owner.

// SameMode reports whether a repository records the same mode for both.
func SameMode(a, b os.FileMode) bool {
	return a&0o100 == b&0o100
}

// filePerm is the permission a file gets for the mode of its source.
func filePerm(mode os.FileMode) os.FileMode {
	if SameMode(mode, 0o100) {
		return 0o755
	}
	return 0o644
}

// setMode makes the regular file at file executable or not, as mode is. The path is checked right
// before the change. Anything else at file, such as a link, keeps its mode.
func setMode(fs billy.Filesystem, file string, mode os.FileMode) error {
	info, err := fs.Lstat(file)
	if err != nil {
		return fmt.Errorf("unable to check the mode of %s: %w", file, err)
	}
	if !info.Mode().IsRegular() || SameMode(info.Mode(), mode) {
		return nil
	}
	changer, ok := fs.(billy.Chmod)
	if !ok {
		return fmt.Errorf("unable to change the mode of %s: the filesystem cannot", file)
	}
	if err := checkPath(fs, file); err != nil {
		return fmt.Errorf("cannot write %s: %w", file, err)
	}
	if err := changer.Chmod(file, filePerm(mode)); err != nil {
		return fmt.Errorf("unable to change the mode of %s: %w", file, err)
	}
	return nil
}

// WriteSourceFile is WriteFile for a copy of a source file: the file gets the mode of the source,
// also when it is there already.
func WriteSourceFile(fs billy.Filesystem, file string, content []byte, mode os.FileMode) error {
	if err := WriteFile(fs, file, content, filePerm(mode)); err != nil {
		return err
	}
	return setMode(fs, file, mode)
}

// WriteFile replaces the content of file, keeping the mode of a file that is there. The path is
// checked right before the write, as in a copy.
func WriteFile(fs billy.Filesystem, file string, content []byte, mode os.FileMode) error {
	if err := checkPath(fs, file); err != nil {
		return fmt.Errorf("cannot write %s: %w", file, err)
	}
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
