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
