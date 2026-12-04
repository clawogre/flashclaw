package diskfifo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"

	"github.com/nsqio/go-diskqueue"
)

// Open creates the two private FIFO directories beneath the supplied data root.
func Open(data *os.Root, name string, cfg Config, logf diskqueue.AppLogFunc) (*Queue, error) {
	parent, err := openDirectory(data, "queue")
	if err != nil {
		return nil, fmt.Errorf("open queue directory: %w", err)
	}
	defer parent.Close()
	root, err := data.OpenRoot("queue")
	if err != nil {
		return nil, fmt.Errorf("anchor queue directory: %w", err)
	}
	defer root.Close()
	info, statErr := parent.Stat()
	actual, rootErr := root.Stat(".")
	if statErr != nil || rootErr != nil || !os.SameFile(info, actual) {
		return nil, errors.New("queue directory replaced")
	}

	main, mainPath, err := openFIFO(root, filepath.Join(data.Name(), "queue"), name)
	if err != nil {
		return nil, err
	}
	retry, retryPath, err := openFIFO(root, filepath.Join(data.Name(), "queue"), name+"-retry")
	if err != nil {
		_ = main.Close()
		return nil, err
	}
	return &Queue{
		regular:  diskqueue.New(name, mainPath, cfg.MaxBytesPerFile, cfg.MinMessage, cfg.MaxMessage, cfg.SyncEvery, cfg.SyncTimeout, logf),
		priority: diskqueue.New(name+"-retry", retryPath, max(cfg.MaxBytesPerFile/64, 1<<20), cfg.MinMessage, cfg.MaxMessage, cfg.SyncEvery, cfg.SyncTimeout, logf),
		dirs:     [2]*os.File{main, retry},
		ready:    make(chan struct{}, 1),
		closed:   make(chan struct{}),
	}, nil
}

func openDirectory(parent *os.Root, name string) (*os.File, error) {
	if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	dir, err := parent.OpenFile(name, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil || info.Mode().Perm() != 0700 || !owned(info, false) {
		_ = dir.Close()
		return nil, errors.New("queue directory must be private and owned by the service user")
	}
	return dir, nil
}

func openFIFO(parent *os.Root, path, name string) (_ *os.File, _ string, err error) {
	dir, err := openDirectory(parent, name)
	if err != nil {
		return nil, "", fmt.Errorf("open FIFO directory %s: %w", name, err)
	}
	defer func() {
		if err != nil {
			_ = dir.Close()
		}
	}()
	entries, err := dir.Readdir(-1)
	if err != nil {
		return nil, "", fmt.Errorf("list FIFO %s: %w", name, err)
	}
	for _, entry := range entries {
		if !entry.Mode().IsRegular() || entry.Mode().Perm() != 0600 || !owned(entry, true) {
			return nil, "", fmt.Errorf("invalid file in FIFO %s", name)
		}
	}
	path = filepath.Join(path, name)
	if runtime.GOOS == "linux" {
		// diskqueue accepts a path. Keep its opens anchored to the validated directory.
		path = "/proc/self/fd/" + strconv.FormatUint(uint64(dir.Fd()), 10)
	}
	info, statErr := dir.Stat()
	actual, pathErr := os.Stat(path)
	if statErr != nil || pathErr != nil || !os.SameFile(info, actual) {
		return nil, "", fmt.Errorf("resolve FIFO directory %s", name)
	}
	return dir, path, nil
}

func owned(info os.FileInfo, singleLink bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && (!singleLink || stat.Nlink == 1)
}
