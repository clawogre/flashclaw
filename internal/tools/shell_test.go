//go:build unix

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunShellWorkspaceAndPipe(t *testing.T) {
	workspace := t.TempDir()
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLASHCLAW_SHELL_TEST_VALUE", "hello world")
	result, err := runShell(t.Context(), workspace, ShellArgs{`pwd -P; printf '%s\n' "$FLASHCLAW_SHELL_TEST_VALUE" | cat`})
	if want := (shellResult{Stdout: resolved + "\nhello world\n"}); err != nil || result != want {
		t.Fatalf("runShell = %#v, %v; want %#v", result, err, want)
	}
}

func TestRunShellNonzero(t *testing.T) {
	result, err := runShell(t.Context(), t.TempDir(), ShellArgs{`printf 'out'; printf 'err' >&2; exit 7`})
	if want := (shellResult{ExitCode: 7, Stdout: "out", Stderr: "err"}); err != nil || result != want {
		t.Fatalf("runShell = %#v, %v; want %#v", result, err, want)
	}
}

func TestRunShellTruncatesOutput(t *testing.T) {
	command := fmt.Sprintf(`printf '%%0*d' %d 0; printf '%%0*d' %d 0 >&2; exit 7`, maxShellOutputBytes+1, maxShellOutputBytes+1)
	value, err := runShell(t.Context(), t.TempDir(), ShellArgs{command})
	if err != nil {
		t.Fatal(err)
	}
	res := value.(shellResult)
	want := strings.Repeat("0", maxShellOutputBytes)
	if res.ExitCode != 7 || !res.Truncated || res.Stdout != want || res.Stderr != want {
		t.Fatalf("exit=%d truncated=%t stdout length=%d stderr length=%d; want exit=7 and both streams capped at %d bytes",
			res.ExitCode, res.Truncated, len(res.Stdout), len(res.Stderr), maxShellOutputBytes)
	}
}

func TestRunShellBlankCommand(t *testing.T) {
	if result, err := runShell(t.Context(), t.TempDir(), ShellArgs{" \n\t"}); err == nil || result != nil {
		t.Fatalf("runShell = %#v, %v; want an error for blank command", result, err)
	}
}

func TestRunShellDeadline(t *testing.T) {
	for _, tt := range []struct{ name, command string }{
		{"waiting shell", "sleep 20 & wait"},
		{"exited shell", "sleep 20 &"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			result, err := runShell(ctx, workspace, ShellArgs{tt.command})
			if !errors.Is(err, context.DeadlineExceeded) || result != nil {
				t.Fatalf("runShell = %#v, %v; want deadline exceeded", result, err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("deadline took %v; child held the output pipes open", elapsed)
			}
		})
	}
}

func TestRegistryRunsShell(t *testing.T) {
	r := New(t.TempDir())
	args, err := json.Marshal(ShellArgs{Command: "printf 'registry ok'; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	var result shellResult
	if err := json.Unmarshal([]byte(r.Execute(t.Context(), "run_shell", string(args))), &result); err != nil {
		t.Fatal(err)
	}
	if want := (shellResult{ExitCode: 3, Stdout: "registry ok"}); result != want {
		t.Fatalf("got %#v, want %#v", result, want)
	}
}
