package memory

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"unicode/utf8"
)

var (
	errInvalidMemoryDir  = errors.New("memory path must be a real directory")
	errReplacedMemoryDir = errors.New("memory directory replaced")
)

func openDir(root *os.Root, name string, mode fs.FileMode) (*os.Root, error) {
	if err := root.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return openExistingDir(root, name, false)
}

// openExistingDir allows an optional child to be absent only at the initial lookup.
func openExistingDir(root *os.Root, name string, optional bool) (*os.Root, error) {
	stat, err := root.Lstat(name)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !stat.IsDir() {
		return nil, errInvalidMemoryDir
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := child.Stat(".")
	if err != nil || !os.SameFile(stat, actual) {
		_ = child.Close()
		return nil, errReplacedMemoryDir
	}
	return child, nil
}

func listDir(root *os.Root) ([]fs.DirEntry, error) {
	return fs.ReadDir(root.FS(), ".")
}

func openMemoryRead(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func readText(root *os.Root, name string, limit int) (string, error) {
	f, err := openMemoryRead(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := readMemoryBytes(f, limit)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", errors.New("memory file is not UTF-8")
	}
	return string(b), nil
}

const unlimitedMemoryRead = -1

func readMemoryBytes(f *os.File, limit int) ([]byte, error) {
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return nil, errors.New("memory file is not regular")
	}
	if limit == unlimitedMemoryRead {
		return io.ReadAll(f)
	}
	if stat.Size() > int64(limit) {
		return nil, errTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, errTooLarge
	}
	return b, nil
}

func markerLine(marker string) string { return blockPrefix + " " + marker + " -->" }

func syncMemoryFile(root *os.Root, f *os.File) error {
	if err := f.Sync(); err != nil {
		return err
	}
	return syncDir(root)
}

func syncDir(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
