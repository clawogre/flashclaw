package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersionDoesNotRequireWorkspace(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	var out bytes.Buffer
	require.NoError(t, dispatch(t.Context(), quietLogger(), []string{"--workspace", missing, "--version"}, &out))
	if want := fmt.Sprintf("flashclaw %s (commit %s)\n", version, buildCommit()); out.String() != want {
		t.Fatalf("version output = %q, want %q", out.String(), want)
	}
}

func TestBotStartupLogsBuildIdentity(t *testing.T) {
	workspace, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	createPrompt(t, workspace)
	writeConfig(t, filepath.Join(data, "flashclaw.yaml"), "model: {}\n")
	var logs bytes.Buffer
	err := dispatch(t.Context(), newLogger(&logs), []string{"--workspace", workspace, "--data-dir", data}, io.Discard)
	require.ErrorContains(t, err, "telegram.token", "expected token validation failure, got %v", err)
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for {
		var entry map[string]any
		err := decoder.Decode(&entry)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if entry["msg"] == "Starting FlashClaw" && entry["version"] == version && entry["commit"] == buildCommit() {
			return
		}
	}
	t.Fatalf("startup log did not contain build identity: %s", logs.String())
}

func TestInstalledSourceInstructionsRequireMatchingSnapshot(t *testing.T) {
	dir := t.TempDir()
	const commit = "0123456789abcdef0123456789abcdef01234567"
	require.Empty(t, installedSourceInstructions(dir, commit))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "source.commit"), []byte(commit+"\n"), 0o644))
	require.Empty(t, installedSourceInstructions(dir, commit))
	source := filepath.Join(dir, "source")
	require.NoError(t, os.Mkdir(source, 0o755))
	require.Contains(t, installedSourceInstructions(dir, commit), source)
	require.Empty(t, installedSourceInstructions(dir, strings.Repeat("a", 40)))
}
