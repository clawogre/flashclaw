package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersionDoesNotRequireWorkspace(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	var out bytes.Buffer
	require.NoError(t, dispatch(t.Context(), quietLogger(), []string{"--workspace", missing, "--version"}, nil, &out))
	if want := fmt.Sprintf("flashclaw %s (commit %s)\n", version, buildCommit()); out.String() != want {
		t.Fatalf("version output = %q, want %q", out.String(), want)
	}
}

func TestBotStartupLogsBuildIdentity(t *testing.T) {
	workspace := t.TempDir()
	createPrompt(t, workspace)
	writeConfig(t, filepath.Join(workspace, "flashclaw.yaml"), "model: {}\n")
	var logs bytes.Buffer
	err := dispatch(t.Context(), newLogger(&logs), []string{"--workspace", workspace}, nil, io.Discard)
	require.ErrorContains(t, err, "telegram.token", "expected token validation failure, got %v", err)
	var e map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &e))
	if e["msg"] != "Starting FlashClaw" || e["version"] != version || e["commit"] != buildCommit() {
		t.Fatalf("startup log did not contain build identity: %s", logs.String())
	}
}
