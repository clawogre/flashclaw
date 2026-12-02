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

func hasBlock(text, marker string) bool {
	return strings.Contains("\n"+text+"\n", "\n"+markerLine(marker)+"\n")
}

func appendBlock(root *os.Root, name, marker, text string) error {
	return appendMemoryBlock(root, name, marker, text, false)
}

func appendDailyBlock(root *os.Root, name, marker, text string) error {
	return appendMemoryBlock(root, name, marker, text, true)
}

func appendMemoryBlock(root *os.Root, name, marker, text string, syncPayload bool) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return errors.New("memory file is not regular")
	}
	if err := writeMemoryBlock(f, marker, text, syncPayload); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncDir(root)
}

type memoryBlockWriter interface {
	WriteString(string) (int, error)
	Sync() error
}

func writeMemoryBlock(f memoryBlockWriter, marker, text string, syncPayload bool) error {
	payload := "\n\n" + text + "\n"
	if syncPayload {
		// A later day's recovery can trust a surviving marker only if the
		// payload was already durable before the marker was written.
		if _, err := f.WriteString(payload); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		payload = ""
	}
	if _, err := f.WriteString(payload + markerLine(marker) + "\n"); err != nil {
		return err
	}
	return f.Sync()
}

func syncDir(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
