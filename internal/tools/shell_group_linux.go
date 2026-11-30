package tools

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open the handle before starting Wait, while the child still owns its PID.
// Group signaling through pidfd is available on recent Linux kernels.
func processGroupHandle(pid int) (signal func(syscall.Signal) error, release func()) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, nil
	}
	signal = func(sig syscall.Signal) error {
		return unix.PidfdSendSignal(fd, sig, nil, unix.PIDFD_SIGNAL_PROCESS_GROUP)
	}
	if err := signal(0); err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
		_ = unix.Close(fd)
		return nil, nil
	}
	return signal, func() { _ = unix.Close(fd) }
}
