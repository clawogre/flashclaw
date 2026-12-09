package tools

import (
	"errors"
	"io/fs"
	"os"
)

// OpenArtifactStateDirectory opens a private, real child for delivery receipts.
func OpenArtifactStateDirectory(base *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := base.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	root, info, err := openChildDir(base, name)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		_ = root.Close()
		return nil, errors.New("artifact state directory must be private")
	}
	return root, nil
}
