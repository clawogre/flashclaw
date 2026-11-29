package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
)

func TestSelectModelBackend(t *testing.T) {
	t.Setenv("FLASHCLAW_MODEL_BACKEND", "")
	t.Setenv("FLASHCLAW_MODEL", "test-model")
	t.Setenv("FLASHCLAW_MODEL_BASE_URL", "https://example.test/v1")
	t.Setenv("FLASHCLAW_MODEL_API_KEY", "test-key")
	p, err := modelFromEnv()
	if _, ok := p.(*model.OpenAI); err != nil || !ok {
		t.Fatalf("default backend %T: %v", p, err)
	}
	t.Setenv("FLASHCLAW_MODEL_BACKEND", "codex-oauth")
	t.Setenv("FLASHCLAW_MODEL_BASE_URL", ":ignored")
	t.Setenv("FLASHCLAW_MODEL_API_KEY", "")
	t.Setenv("FLASHCLAW_CODEX_STATE_DIR", filepath.Join(t.TempDir(), "credentials"))
	p, err = modelFromEnv()
	if _, ok := p.(*codex.Model); err != nil || !ok {
		t.Fatalf("Codex backend %T: %v", p, err)
	}
	t.Setenv("FLASHCLAW_MODEL_BACKEND", "invalid")
	if p, err := modelFromEnv(); p != nil || err == nil {
		t.Fatalf("invalid backend should not fall back: %T, %v", p, err)
	}
}

func TestLocalAskWithMissingCodexSessionDoesNotFallBack(t *testing.T) {
	t.Setenv("FLASHCLAW_MODEL_BACKEND", "codex-oauth")
	t.Setenv("FLASHCLAW_MODEL", "test-model")
	t.Setenv("FLASHCLAW_MODEL_API_KEY", "a-key-that-must-not-be-used")
	t.Setenv("FLASHCLAW_MODEL_BASE_URL", "https://example.test/v1")
	t.Setenv("FLASHCLAW_DB_PATH", filepath.Join(t.TempDir(), "history.sqlite3"))
	t.Setenv("FLASHCLAW_CODEX_STATE_DIR", filepath.Join(t.TempDir(), "credentials"))
	var out bytes.Buffer
	err := ask(t.Context(), strings.NewReader("hi"), &out)
	if !errors.Is(err, codex.ErrLoginRequired) || out.Len() != 0 {
		t.Fatalf("expected login error without any output, got %q, %v", out.String(), err)
	}
}
