//go:build !unix

package tools

import (
	"context"
	"errors"
)

func runShellCommand(context.Context, string, string) (any, error) {
	return nil, errors.New("shell execution requires Unix")
}

func startGuardedShell(string, string, string, chan<- struct{}, func() error) (backgroundProcess, error) {
	return nil, errors.New("shell execution requires Unix")
}
