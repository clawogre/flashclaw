//go:build !unix

package tools

import (
	"context"
	"errors"
)

func runShell(context.Context, string, ShellArgs) (any, error) {
	return nil, errors.New("shell execution requires Unix")
}
