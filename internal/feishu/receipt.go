package feishu

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

func (b bot) receiptPath(in incoming) string {
	digest := sha256.Sum256([]byte(in.chat + "\x00" + in.id))
	return filepath.Join(b.state, hex.EncodeToString(digest[:])+".receipt")
}

// claim persists an empty marker before work begins. Never remove it on an
// ambiguous write or after a failed turn.
func (b bot) claim(in incoming) (bool, error) {
	path := b.receiptPath(in)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, fs.ErrExist) {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != 0 {
			return false, errors.New("invalid Feishu receipt")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return false, err
	}
	if err := syncDirectory(b.state); err != nil {
		return false, err
	}
	return true, nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
