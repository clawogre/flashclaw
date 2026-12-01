package memory

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"
)

func openDir(root *os.Root, name string, mode fs.FileMode) (*os.Root, error) {
	if err := root.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	stat, err := root.Lstat(name)
	if err != nil || !stat.IsDir() {
		return nil, errors.New("memory path must be a real directory")
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := child.Stat(".")
	if err != nil || !os.SameFile(stat, actual) {
		_ = child.Close()
		return nil, errors.New("memory directory replaced")
	}
	return child, nil
}

func listDir(root *os.Root) ([]fs.DirEntry, error) {
	return fs.ReadDir(root.FS(), ".")
}

func readText(root *os.Root, name string, limit int) (string, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return "", errors.New("memory file is not regular")
	}
	if stat.Size() > int64(limit) {
		return "", errTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return "", err
	}
	if len(b) > limit {
		return "", errTooLarge
	}
	if !utf8.Valid(b) {
		return "", errors.New("memory file is not UTF-8")
	}
	return string(b), nil
}

func markerLine(marker string) string { return blockPrefix + " " + marker + " -->" }

func hasBlock(text, marker string) bool {
	return strings.Contains("\n"+text+"\n", "\n"+markerLine(marker)+"\n")
}

func appendBlock(root *os.Root, name, marker, text string) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return errors.New("memory file is not regular")
	}
	// Put the commit marker after the payload so a partial append is not a completed block.
	if _, err = f.WriteString("\n\n" + text + "\n" + markerLine(marker) + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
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
