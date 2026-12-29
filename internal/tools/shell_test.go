//go:build unix

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/workspace"
)

func shellTestWorkspace(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	return t.TempDir()
}

func TestRunShellLoadsLoginProfile(t *testing.T) {
	workspace := shellTestWorkspace(t)
	home := os.Getenv("HOME")
	profile := filepath.Join(home, ".bash_profile")
	require.NoError(t, os.WriteFile(profile, []byte("export FLASHCLAW_TEST_LOGIN_PROFILE=loaded\n"), 0600))
	result, err := runShell(t.Context(), workspace, ShellArgs{
		Command:     `shopt -q login_shell && printf '%s\n' "$HOME" "$FLASHCLAW_TEST_LOGIN_PROFILE"`,
		Description: "Check normal Bash login profile loading",
	})
	if want := (shellResult{Stdout: home + "\nloaded\n"}); err != nil || result != want {
		t.Fatalf("runShell = %#v, %v; want %#v", result, err, want)
	}
}

func TestRunShellWorkspaceAndPipe(t *testing.T) {
	workspace := shellTestWorkspace(t)
	resolved, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	t.Setenv("FLASHCLAW_SHELL_TEST_VALUE", "hello world")
	result, err := runShell(t.Context(), workspace, ShellArgs{Command: `pwd -P; printf '%s\n' "$FLASHCLAW_SHELL_TEST_VALUE" | cat`, Description: "Check shell workspace and pipeline"})
	if want := (shellResult{Stdout: resolved + "\nhello world\n"}); err != nil || result != want {
		t.Fatalf("runShell = %#v, %v; want %#v", result, err, want)
	}
}

func TestRunShellPreservesConfiguredWorkspaceAlias(t *testing.T) {
	disk := shellTestWorkspace(t)
	alias := filepath.Join(t.TempDir(), "install")
	require.NoError(t, os.Symlink(disk, alias))
	for _, name := range []string{"workspace", "data"} {
		require.NoError(t, os.Mkdir(filepath.Join(disk, name), 0700))
	}
	logical := filepath.Join(alias, "workspace")
	physical, err := filepath.EvalSymlinks(logical)
	require.NoError(t, err)
	layout, err := workspace.ResolveLayout(logical, filepath.Join(alias, "data"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(logical, "fixture"), []byte("relative file\n"), 0600))
	registry := NewWithData(layout.WorkDir, layout.DataDir)
	output := registry.Execute(t.Context(), "exec_command", `{"command":"pwd; pwd -P; cat fixture","description":"Check logical and physical workspace paths"}`)
	var result shellResult
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	require.Equal(t, shellResult{Stdout: logical + "\n" + physical + "\nrelative file\n"}, result, output)
}

func TestUnscopedShellOmitsInheritedSessionID(t *testing.T) {
	t.Setenv("FLASHCLAW_SESSION_ID", "inherited-spoof")
	value, err := runShell(t.Context(), shellTestWorkspace(t), ShellArgs{
		Command: `printf '%s' "${FLASHCLAW_SESSION_ID-unset}"`, Description: "Check unscoped environment",
	})
	require.NoError(t, err)
	require.Equal(t, shellResult{Stdout: "unset"}, value)
	require.Equal(t, "inherited-spoof", os.Getenv("FLASHCLAW_SESSION_ID"))
}

func TestRunShellNonzero(t *testing.T) {
	result, err := runShell(t.Context(), shellTestWorkspace(t), ShellArgs{Command: `printf 'out'; printf 'err' >&2; exit 7`, Description: "Check shell exit status"})
	if want := (shellResult{ExitCode: 7, Stdout: "out", Stderr: "err"}); err != nil || result != want {
		t.Fatalf("runShell = %#v, %v; want %#v", result, err, want)
	}
}

func TestRunShellTruncatesOutput(t *testing.T) {
	command := fmt.Sprintf(`printf '%%0*d' %d 0; printf '%%0*d' %d 0 >&2; exit 7`, maxShellOutputBytes+1, maxShellOutputBytes+1)
	value, err := runShell(t.Context(), shellTestWorkspace(t), ShellArgs{Command: command, Description: "Check shell output limits"})
	require.NoError(t, err)
	res := value.(shellResult)
	want := strings.Repeat("0", maxShellOutputBytes)
	if res.ExitCode != 7 || !res.Truncated || res.Stdout != want || res.Stderr != want {
		t.Fatalf("exit=%d truncated=%t stdout length=%d stderr length=%d; want exit=7 and both streams capped at %d bytes",
			res.ExitCode, res.Truncated, len(res.Stdout), len(res.Stderr), maxShellOutputBytes)
	}
}

func TestRunShellBlankCommand(t *testing.T) {
	if result, err := runShell(t.Context(), shellTestWorkspace(t), ShellArgs{Command: " \n\t", Description: "Check blank command validation"}); err == nil || result != nil {
		t.Fatalf("runShell = %#v, %v; want an error for blank command", result, err)
	}
}

func TestRunShellDeadline(t *testing.T) {
	for _, tt := range []struct{ name, command string }{
		{"waiting shell", "sleep 20 & wait"},
		{"exited shell", "sleep 20 &"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workspace := shellTestWorkspace(t)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			result, err := runShell(ctx, workspace, ShellArgs{Command: tt.command, Description: "Check shell cancellation"})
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
	r := New(shellTestWorkspace(t))
	args, err := json.Marshal(ShellArgs{Command: "printf 'registry ok'; exit 3", Description: "Check registry shell dispatch"})
	require.NoError(t, err)
	var result shellResult
	require.NoError(t, json.Unmarshal([]byte(r.Execute(t.Context(), "exec_command", string(args))), &result))
	if want := (shellResult{ExitCode: 3, Stdout: "registry ok"}); result != want {
		t.Fatalf("got %#v, want %#v", result, want)
	}
}

func TestRegistryReportsShellDescriptionBeforeExecution(t *testing.T) {
	workspace := shellTestWorkspace(t)
	marker := filepath.Join(workspace, "marker")
	description := strings.Repeat("检", 80)
	var reports int
	ctx := WithActivitySink(t.Context(), func(name, detail string) {
		reports++
		if name != "exec_command" || detail != description {
			t.Errorf("shell activity = %q %q; want only the trimmed description", name, detail)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("shell report did not precede execution: stat error %v", err)
		}
	})
	args, err := json.Marshal(ShellArgs{
		Command:     "printf 'private command output'; printf marker > marker",
		Description: " \u3000" + description + "  ",
	})
	require.NoError(t, err)
	result := New(workspace).Execute(ctx, "exec_command", string(args))
	if !strings.Contains(result, `"stdout":"private command output"`) || reports != 1 {
		t.Fatalf("result = %s; shell reports = %d, want one report", result, reports)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "marker" {
		t.Fatalf("shell marker = %q, error %v", data, err)
	}
}

func TestRegistryRejectsInvalidShellDescriptionBeforeReportingOrExecution(t *testing.T) {
	workspace := shellTestWorkspace(t)
	ctx := WithActivitySink(t.Context(), func(name, detail string) {
		t.Errorf("unexpected activity for invalid description: %q %q", name, detail)
	})
	r := New(workspace)
	check := func(t *testing.T, args string) {
		t.Helper()
		if result := r.Execute(ctx, "exec_command", args); !strings.Contains(result, `"error":`) {
			t.Fatalf("invalid shell description was accepted: %s", result)
		}
		if _, err := os.Stat(filepath.Join(workspace, "marker")); !os.IsNotExist(err) {
			t.Fatalf("invalid shell description reached execution: stat error %v", err)
		}
	}
	const command = "printf marker > marker"
	check(t, `{"command":"printf marker > marker"}`)
	check(t, `{"command":"printf marker > marker","description":null}`)
	check(t, `{"command":"printf marker > marker","description":27}`)
	for _, tc := range []struct{ name, description string }{
		{"empty", ""},
		{"blank", " \u3000 "},
		{"too long", strings.Repeat("检", 81)},
		{"newline", "first\nsecond"},
		{"trailing newline", "trailing\n"},
		{"carriage return", "leading\r"},
		{"tab", "leading\t"},
		{"escape", "escape\x1b"},
		{"next line", "next\u0085line"},
		{"line separator", "line\u2028separator"},
		{"paragraph separator", "separator\u2029"},
		{"direction override", "override\u202e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := json.Marshal(ShellArgs{Command: command, Description: tc.description})
			require.NoError(t, err)
			check(t, string(args))
		})
	}
	if result, err := runShell(ctx, workspace, ShellArgs{Command: command}); err == nil || result != nil {
		t.Fatalf("direct runShell accepted missing description: %#v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "marker")); !os.IsNotExist(err) {
		t.Fatalf("direct runShell reached execution: stat error %v", err)
	}
}
