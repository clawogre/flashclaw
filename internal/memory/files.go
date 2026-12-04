package memory

import (
	"bufio"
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

// scanMemoryLines visits lines that fit in the read buffer, including their
// line endings. A longer line is skipped in full. The visitor can stop early.
func scanMemoryLines(f *os.File, visit func([]byte) bool) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("memory file is not regular")
	}
	reader := bufio.NewReader(f)
	continued := false
	for {
		line, err := reader.ReadSlice('\n')
		switch err {
		case bufio.ErrBufferFull:
			continued = true
			continue
		case nil, io.EOF:
			if !continued && len(line) != 0 && !visit(line) {
				return nil
			}
			if err == io.EOF {
				return nil
			}
			continued = false
		default:
			return err
		}
	}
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
	if err := writeMemoryBlock(f, marker, text); err != nil {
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

func writeMemoryBlock(f memoryBlockWriter, marker, text string) error {
	// Make the payload durable before publishing its commit marker.
	if _, err := f.WriteString("\n\n" + text + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.WriteString(markerLine(marker) + "\n"); err != nil {
		return err
	}
	return f.Sync()
}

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
