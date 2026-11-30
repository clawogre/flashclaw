//go:build !unix

package tools

import (
	"context"
	"errors"
)

func runShellCommand(context.Context, string, string) (any, error) {
	return nil, errors.New("shell execution requires Unix")
}

func startBackgroundProcess(string, string, chan<- struct{}) (backgroundProcess, error) {
	return nil, errors.New("shell execution requires Unix")
}
