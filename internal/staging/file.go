// Package staging keeps incomplete writes out of destination directories.
package staging

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"flashclaw/internal/generatedid"
)

// Create allocates a private temporary file; the caller closes and removes it.
func Create() (*os.File, error) {
	dir := filepath.Join(os.TempDir(), "flashclaw")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || uint64(stat.Uid) != uint64(os.Geteuid()) {
		return nil, fmt.Errorf("staging directory %s must be private and owned by the service account", dir)
	}
	return os.OpenFile(filepath.Join(dir, generatedid.New(generatedid.TempFile)), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
}

// Publish opens the complete private source before applying the final permissions.
// The returned open file pins the
// published inode, including when a cross-device copy created a different one.
func Publish(src string, root *os.Root, name string, mode fs.FileMode, replace bool) (*os.File, error) {
	if !filepath.IsLocal(name) || name != filepath.Base(name) || name == "." {
		return nil, fs.ErrInvalid
	}
	parent, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	err = publishLocal(f, parent, name, mode, replace)
	if err == nil {
		return f, nil
	}
	defer f.Close()
	if !errors.Is(err, unix.EXDEV) {
		return nil, err
	}
	// On a different mount publish directly; creation inherits the destination group.
	if replace {
		if err := unix.Unlinkat(int(parent.Fd()), name, 0); err != nil {
			return nil, err
		}
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(out, f)
	if err == nil {
		err = out.Chmod(mode.Perm())
	}
	if err == nil {
		err = out.Sync()
	}
	if err != nil {
		saved, statErr := out.Stat()
		if current, e := root.Lstat(name); statErr == nil && e == nil && os.SameFile(saved, current) {
			_ = root.Remove(name)
		}
		_ = out.Close()
		return nil, err
	}
	return out, nil
}

// Link and rename preserve the source inode, so apply the destination group's
// inheritance explicitly before publishing it. Cross-device copies do not need this.
func publishLocal(f, parent *os.File, name string, mode fs.FileMode, replace bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	dir, err := parent.Stat()
	if err != nil {
		return err
	}
	fileStat := info.Sys().(*syscall.Stat_t)
	dirStat := dir.Sys().(*syscall.Stat_t)
	if fileStat.Dev != dirStat.Dev {
		return unix.EXDEV
	}
	if dir.Mode()&os.ModeSetgid != 0 && fileStat.Gid != dirStat.Gid {
		if err := f.Chown(-1, int(dirStat.Gid)); err != nil {
			return fmt.Errorf("inherit destination directory group: %w", err)
		}
	}
	if info.Mode().Perm() != mode.Perm() {
		if err := f.Chmod(mode.Perm()); err != nil {
			return err
		}
	}
	if replace {
		return unix.Renameat(unix.AT_FDCWD, f.Name(), int(parent.Fd()), name)
	}
	return unix.Linkat(unix.AT_FDCWD, f.Name(), int(parent.Fd()), name, 0)
}
