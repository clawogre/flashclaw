//go:build unix && !linux

package tools

import "syscall"

func processGroupHandle(int) (func(syscall.Signal) error, func()) {
	return nil, nil
}
