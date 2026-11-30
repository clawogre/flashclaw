package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionDoesNotRequireWorkspace(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	var out bytes.Buffer
	if err := dispatch(t.Context(), quietLogger(), []string{"--workspace", missing, "--version"}, nil, &out); err != nil {
		t.Fatal(err)
	}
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
	if err == nil || !strings.Contains(err.Error(), "telegram.token") {
		t.Fatalf("expected token validation failure, got %v", err)
	}
	var e map[string]any
	if err := json.Unmarshal(logs.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	if e["msg"] != "Starting FlashClaw" || e["version"] != version || e["commit"] != buildCommit() {
		t.Fatalf("startup log did not contain build identity: %s", logs.String())
	}
}
