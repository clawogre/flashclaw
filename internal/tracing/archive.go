package tracing

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	archiveDiskLimit = 64 << 20
	archiveFileLimit = 128
	archiveRetention = 7 * 24 * time.Hour
)

var archiveName = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-(input|output)\.json(\.tmp)?$`)

type payloadArchive struct{ root *os.Root }

func openArchive(dir, workspace string) *payloadArchive {
	if !filepath.IsAbs(dir) || workspace == "" {
		return nil
	}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil || !privateDirectory(info) {
		return nil
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil || canonical != dir {
		return nil
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return nil
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil || containsPath(workspace, canonical) || containsPath(canonical, workspace) {
		return nil
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil
	}
	opened, err := root.Stat(".")
	if err != nil || !privateDirectory(opened) || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil
	}
	return &payloadArchive{root: root}
}

func privateDirectory(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.IsDir() && info.Mode().Perm() == 0700 && ok && int(stat.Uid) == os.Geteuid()
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func (a *payloadArchive) sweep() string {
	dir, err := a.root.Open(".")
	if err != nil {
		return "archive_write_failed"
	}
	defer dir.Close()
	info, err := dir.Stat()
	pathInfo, pathErr := os.Lstat(a.root.Name())
	if err != nil || pathErr != nil || !privateDirectory(info) || !os.SameFile(info, pathInfo) {
		return "archive_invalid"
	}
	return a.prune(dir)
}

func (a *payloadArchive) prune(dir *os.File) string {
	entries, err := dir.ReadDir(archiveFileLimit + 2)
	if err != nil && !errors.Is(err, io.EOF) {
		return "archive_write_failed"
	}
	if len(entries) > archiveFileLimit+1 {
		return "archive_capacity"
	}
	var size int64
	cutoff := time.Now().Add(-archiveRetention)
	for _, entry := range entries {
		name := entry.Name()
		info, err := a.root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !archiveName.MatchString(name) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return "archive_invalid"
		}
		if strings.HasSuffix(name, ".tmp") || info.ModTime().Before(cutoff) {
			if err := a.root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "archive_write_failed"
			}
			continue
		}
		if info.Size() > archiveDiskLimit-size {
			return "archive_capacity"
		}
		size += info.Size()
	}
	return ""
}
