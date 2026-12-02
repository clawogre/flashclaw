//go:build !linux

package telegram

import "os"

func openWorkspaceVisualFile(_, _ string) (*os.File, error) {
	return nil, errVisualLocalPath
}
