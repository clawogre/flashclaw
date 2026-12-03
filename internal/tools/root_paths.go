package tools

import (
	"errors"
	"os"
)

var errNotRealDirectory = errors.New("path components must be real directories, not symlinks")

// Walk one name at a time without following symlinks, and verify that the
// opened directory has the identity checked before OpenRoot.
func openChildDir(root *os.Root, name string) (*os.Root, os.FileInfo, error) {
	expected, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !expected.IsDir() || expected.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errNotRealDirectory
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	actual, err := child.Lstat(".")
	if err != nil || !os.SameFile(expected, actual) {
		_ = child.Close()
		return nil, nil, errors.New("directory changed while opening it")
	}
	return child, actual, nil
}

func openRootedText(root *os.Root, name string, access int) (*os.File, error) {
	return openRootedRegular(root, name, access, checkReadable)
}

// The caller supplies the file type and size rules, applied before and after OpenFile.
func openRootedRegular(root *os.Root, name string, access int, check func(os.FileInfo) error) (*os.File, error) {
	expected, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if err := check(expected); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(name, access|nonblockingRead, 0)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(expected, actual) {
		_ = f.Close()
		return nil, errors.New("file changed while opening it")
	}
	if err := check(actual); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func readRootedText(root *os.Root, name string, access int) ([]byte, os.FileInfo, error) {
	f, err := openRootedText(root, name, access)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	return readText(f)
}
