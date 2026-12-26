package vision

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"flashclaw/internal/staging"
)

var (
	ErrImageStoreUnavailable = errors.New("image store unavailable")
	ErrInvalidID             = errors.New("invalid image ID")
	ErrImageNotFound         = errors.New("image ID not found")
	ErrImageMismatch         = errors.New("stored image does not match its identifier or metadata")
)

func IsID(id string) bool {
	hash, suffix, ok := strings.Cut(id, ".")
	if !ok || len(hash) != 40 || mimeForSuffix("."+suffix) == "" || hash != strings.ToLower(hash) {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func imagePath(id string) string { return filepath.Join("image", id[:2], id) }

func readStoredFile(root *os.Root, path string, size int64) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, ErrImageMismatch
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, actual) || actual.Size() != size {
		return nil, ErrImageMismatch
	}
	body, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != size {
		return nil, ErrImageMismatch
	}
	return body, nil
}

func publishImage(root *os.Root, id string, body []byte) error {
	path := imagePath(id)
	shard := filepath.Dir(path)
	if err := root.MkdirAll(shard, 0700); err != nil {
		return err
	}
	if _, err := root.Lstat(path); err == nil {
		return confirmExistingImage(root, path, body)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := staging.Create()
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	dir, err := root.OpenRoot(shard)
	if err != nil {
		return err
	}
	defer dir.Close()
	published, err := staging.Publish(f.Name(), dir, id, 0600, false)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return confirmExistingImage(root, path, body)
		}
		return err
	}
	if err := published.Close(); err != nil {
		return err
	}
	return syncImageDirectories(root, shard)
}

func confirmExistingImage(root *os.Root, path string, body []byte) error {
	existing, err := readStoredFile(root, path, int64(len(body)))
	if err != nil {
		return err
	}
	// Compare full content, not SHA-1 alone; never overwrite an existing ID.
	if !bytes.Equal(existing, body) {
		return ErrImageMismatch
	}
	return syncImageDirectories(root, filepath.Dir(path))
}

func syncImageDirectories(root *os.Root, shard string) error {
	for _, path := range []string{shard, "image", "."} {
		dir, err := root.Open(path)
		if err != nil {
			return err
		}
		err = dir.Sync()
		if closeErr := dir.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}
