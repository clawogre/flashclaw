package tracing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	archivePayloadLimit = 4 << 20
	archiveDiskLimit    = 64 << 20
	archiveFileLimit    = 128
	archiveRetention    = 7 * 24 * time.Hour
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

func (a *payloadArchive) locked(use func(*os.File) string) string {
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
	// Bot and CLI processes may share the archive. Lock its directory handle
	// so pruning and quota checks are atomic across writers and crash-safe.
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return "archive_busy"
		}
		return "archive_write_failed"
	}
	return use(dir)
}

func (a *payloadArchive) prune(dir *os.File) (count int, size int64, reason string) {
	entries, err := dir.ReadDir(archiveFileLimit + 2)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, "archive_write_failed"
	}
	if len(entries) > archiveFileLimit+1 {
		return 0, 0, "archive_capacity"
	}
	cutoff := time.Now().Add(-archiveRetention)
	for _, entry := range entries {
		name := entry.Name()
		info, err := a.root.Lstat(name)
		if err != nil || !archiveName.MatchString(name) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return 0, 0, "archive_invalid"
		}
		if strings.HasSuffix(name, ".tmp") || info.ModTime().Before(cutoff) {
			if err := a.root.Remove(name); err != nil {
				return 0, 0, "archive_write_failed"
			}
			continue
		}
		count++
		if info.Size() > archiveDiskLimit-size {
			return 0, 0, "archive_capacity"
		}
		size += info.Size()
	}
	return count, size, ""
}

func (a *payloadArchive) sweep() string {
	return a.locked(func(dir *os.File) string {
		_, _, reason := a.prune(dir)
		return reason
	})
}

func (a *payloadArchive) store(ctx context.Context, name string, body []byte) (string, string) {
	reason := a.locked(func(dir *os.File) string {
		count, size, reason := a.prune(dir)
		if reason != "" {
			return reason
		}
		if count >= archiveFileLimit || int64(len(body)) > archiveDiskLimit-size {
			return "archive_capacity"
		}
		if _, err := a.root.Lstat(name); !errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
			return "archive_write_failed"
		}
		tmp := name + ".tmp"
		f, err := a.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "archive_write_failed"
		}
		defer a.root.Remove(tmp)
		err = f.Chmod(0600)
		if err == nil {
			_, err = f.Write(body)
		}
		if closeErr := f.Close(); err != nil || closeErr != nil || ctx.Err() != nil {
			return "archive_write_failed"
		}
		if err := a.root.Rename(tmp, name); err != nil {
			return "archive_write_failed"
		}
		return ""
	})
	if reason != "" {
		return "", reason
	}
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:]), ""
}
