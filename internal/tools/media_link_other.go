//go:build !unix && !windows

package tools

import "os"

func hasOneMediaLink(_ *os.File, _ os.FileInfo) bool { return false }
