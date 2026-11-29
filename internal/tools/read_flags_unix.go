//go:build unix

package tools

import "syscall"

// A special file could replace a regular file between Stat and Open. Use
// nonblocking open on Unix, then verify the actual descriptor before reading.
const nonblockingRead = syscall.O_NONBLOCK
