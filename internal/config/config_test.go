package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func configFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), DefaultPath)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAllSettings(t *testing.T) {
	t.Setenv("FLASHCLAW_MODEL", "old-value")
	path := configFile(t, "telegram:\n  token: 'test:only'\n  chat_id: -1009876543210\n  user_id: 9876543210\n"+
		"model:\n  backend: openai-compatible\n  name: test-model\n  base_url: https://example.test/v1\n  api_key: test-key\n"+
		"storage:\n  db_path: /private/test.sqlite3\ncodex:\n  state_dir: /private/codex\n"+
		"tracing:\n  capture_content: true\n  endpoint: https://traces.example.invalid/api/public/otel/v1/traces\n  public_key: pk-test\n  secret_key: sk-test\n  archive_dir: /private/trace-archive\n", 0600)
	got, err := Load(path)
	want := Config{
		Telegram: Telegram{Token: "test:only", ChatID: -1009876543210, UserID: 9876543210},
		Model:    Model{Backend: "openai-compatible", Name: "test-model", BaseURL: "https://example.test/v1", APIKey: "test-key"},
		Storage:  Storage{DBPath: "/private/test.sqlite3"},
		Codex:    Codex{StateDir: "/private/codex"},
		Tracing:  Tracing{CaptureContent: true, Endpoint: "https://traces.example.invalid/api/public/otel/v1/traces", PublicKey: "pk-test", SecretKey: "sk-test", ArchiveDir: "/private/trace-archive"},
	}
	if err != nil || got != want {
		t.Fatalf("Load did not return the configured values: %v", err)
	}
}

func TestLoadRejectsInvalidYAMLWithoutDisclosingValues(t *testing.T) {
	const secret = "never-print-this"
	for _, tt := range []struct{ name, content, message string }{
		{"unknown block", secret + ": true\n", "invalid YAML"},
		{"wrong field", "telegram:\n  tokne: " + secret + "\n", "invalid YAML"},
		{"wrong type", "telegram:\n  user_id: " + secret + "\n", "invalid YAML"},
		{"duplicate field", "model:\n  name: " + secret + "\n  name: two\n", "invalid YAML"},
		{"syntax error", "model: [" + secret, "invalid YAML"},
		{"multiple documents", "{}\n---\nmodel: " + secret + "\n", "exactly one"},
		{"empty", "# only a comment\n", "YAML mapping"},
		{"null", "null\n", "YAML mapping"},
		{"sequence", "- " + secret + "\n", "invalid YAML"},
		{"oversized", "# " + strings.Repeat(secret, maxFileSize/len(secret)+1), "64 KiB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(configFile(t, tt.content, 0600))
			if err == nil || !strings.Contains(err.Error(), tt.message) || strings.Contains(err.Error(), secret) {
				t.Fatalf("unexpected loading diagnostic: %v", err)
			}
		})
	}
}

func TestLoadChecksPermissionsOnlyForSecrets(t *testing.T) {
	for _, content := range []string{"telegram: {token: never-print-this}", "model: {api_key: never-print-this}",
		"tracing: {public_key: never-print-this}", "tracing: {secret_key: never-print-this}"} {
		for _, mode := range []os.FileMode{0644, 0640, 0700, 0400} {
			if _, err := Load(configFile(t, content, mode)); err == nil || !strings.Contains(err.Error(), "0600") || strings.Contains(err.Error(), "never-print-this") {
				t.Errorf("mode %o: expected a safe permission error, got %v", mode, err)
			}
		}
	}
	if cfg, err := Load(configFile(t, "model: {backend: codex-oauth}", 0644)); err != nil || cfg.Tracing.CaptureContent {
		t.Fatalf("expected default disabled tracing and no load error: %v", err)
	}
}

func TestLoadRejectsMissingAndNonRegularFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(filepath.Join(dir, DefaultPath)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("directory: %v", err)
	}
}
