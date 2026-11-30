//go:build !unix

package tools

import (
	"context"
	"errors"
	"io"
)

func runBash(context.Context, string, string, io.Writer, io.Writer, bool) (int, error) {
	return 0, errors.New("shell execution requires Unix")
}
