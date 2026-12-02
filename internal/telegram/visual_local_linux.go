//go:build linux

package telegram

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func openWorkspaceVisualFile(workspace, path string) (*os.File, error) {
	root, err := unix.Openat2(unix.AT_FDCWD, workspace, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC | unix.O_DIRECTORY,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, errVisualLocalPath
	}
	defer unix.Close(root)
	// Pin the file without opening it for I/O. Reject symlinks and mount
	// crossings atomically, including in ancestors of the leaf.
	fd, err := unix.Openat2(root, path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, errVisualLocalPath
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return nil, errVisualLocalPath
	}
	if stat.Size > maxDownloadBytes {
		return nil, vision.ErrSourceSafetyLimit
	}
	// This trusted descriptor path reopens the same regular inode with the
	// service account's read permissions. The user path is never reopened.
	file, err := os.Open("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return nil, errVisualLocalPath
	}
	return file, nil
}
