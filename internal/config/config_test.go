package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
		Memory:   Memory{Enabled: true},
		Storage:  Storage{DBPath: "/private/test.sqlite3"},
		Codex:    Codex{StateDir: "/private/codex"},
		Tracing:  Tracing{CaptureContent: true, Endpoint: "https://traces.example.invalid/api/public/otel/v1/traces", PublicKey: "pk-test", SecretKey: "sk-test", ArchiveDir: "/private/trace-archive"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load did not return the configured values: %v", err)
	}
}

func TestLoadMemoryEnabled(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		enabled       bool
	}{
		{"omitted", "{}", true},
		{"empty block", "memory: {}", true},
		{"enabled", "memory: {enabled: true}", true},
		{"disabled", "memory: {enabled: false}", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(configFile(t, tt.content, 0600))
			if err != nil || cfg.Memory.Enabled != tt.enabled {
				t.Fatalf("memory.enabled = %t, want %t (load error: %v)", cfg.Memory.Enabled, tt.enabled, err)
			}
		})
	}
}

func TestLoadRejectsInvalidYAMLWithoutDisclosingValues(t *testing.T) {
	const secret = "never-print-this"
	for _, tt := range []struct{ name, content, message string }{
		{"unknown block", secret + ": true\n", "invalid YAML"},
		{"wrong field", "telegram:\n  tokne: " + secret + "\n", "invalid YAML"},
		{"wrong memory field", "memory:\n  enable: " + secret + "\n", "invalid YAML"},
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

func TestLoadGroupChatIDs(t *testing.T) {
	for _, tc := range []struct {
		name, values, diagnostic string
		want                     []int64
	}{
		{name: "omitted"},
		{name: "empty", values: "[]"},
		{name: "valid", values: "[-1001234567890, -234]", want: []int64{-1001234567890, -234}},
		{name: "same as primary", values: "[-987]", diagnostic: "duplicates"},
		{name: "duplicates", values: "[-12, -12]", diagnostic: "duplicates"},
		{name: "zero", values: "[0]", diagnostic: "negative"},
		{name: "positive", values: "[12]", diagnostic: "negative"},
		{name: "floating point", values: "[-12.5]", diagnostic: "invalid YAML"},
		{name: "quoted", values: "['-12']", diagnostic: "invalid YAML"},
		{name: "null entry", values: "[null]", diagnostic: "invalid YAML"},
		{name: "scalar", values: "-12", diagnostic: "invalid YAML"},
		{name: "overflow", values: "[-9223372036854775809]", diagnostic: "invalid YAML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := "telegram:\n  chat_id: -987\n  user_id: 321\n"
			if tc.values != "" {
				content += "  group_chat_ids: " + tc.values + "\n"
			}
			got, err := Load(configFile(t, content, 0600))
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Fatalf("expected %s, got %v", tc.diagnostic, err)
				}
				return
			}
			if err != nil || got.Telegram.ChatID != -987 || !slices.Equal([]int64(got.Telegram.GroupChatIDs), tc.want) {
				t.Fatalf("unexpected group config, err=%v", err)
			}
		})
	}
}

func TestLoadImageRequestMaxBytes(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, wantError string
		main, summary         byteLimit
	}{
		{name: "omitted", yaml: "model: {}\nsummary_model: {}"},
		{name: "independent limits", yaml: "model: {image_request_max_bytes: 1024}\nsummary_model: {image_request_max_bytes: 2048}", main: 1024, summary: 2048},
		{name: "explicit zero", yaml: "model: {image_request_max_bytes: 0}\nsummary_model: {image_request_max_bytes: 0}"},
		{name: "negative primary", yaml: "model: {image_request_max_bytes: -1}", wantError: "model.image_request_max_bytes must be nonnegative"},
		{name: "negative summary", yaml: "summary_model: {image_request_max_bytes: -1}", wantError: "summary_model.image_request_max_bytes must be nonnegative"},
		{name: "fractional", yaml: "model: {image_request_max_bytes: 1.5}", wantError: "invalid YAML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(configFile(t, tc.yaml, 0600))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("wanted %q, got %v", tc.wantError, err)
				}
			} else if err != nil || cfg.Model.ImageRequestMaxBytes != tc.main || cfg.SummaryModel == nil ||
				cfg.SummaryModel.ImageRequestMaxBytes != tc.summary {
				t.Fatalf("unexpected image limits: %+v, %v", cfg, err)
			}
		})
	}
}

func TestImageTokensPerImageConfig(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, badField string
		main, summary        int
	}{
		{name: "missing", yaml: "model: {}"},
		{name: "separate endpoints", yaml: "model: {image_tokens_per_image: 1200}\nsummary_model: {image_tokens_per_image: 850}", main: 1200, summary: 850},
		{name: "zero", yaml: "model: {image_tokens_per_image: 0}\nsummary_model: {image_tokens_per_image: 0}"},
		{name: "negative", yaml: "model: {image_tokens_per_image: -1}", badField: "model"},
		{name: "fractional", yaml: "summary_model: {image_tokens_per_image: 2.5}", badField: "summary_model"},
		{name: "quoted", yaml: "model: {image_tokens_per_image: '2'}", badField: "model"},
		{name: "null", yaml: "summary_model: {image_tokens_per_image: null}", badField: "summary_model"},
		{name: "huge", yaml: "model: {image_tokens_per_image: 18446744073709551616}", badField: "model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(configFile(t, tc.yaml, 0600))
			if tc.badField != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.badField+".image_tokens_per_image ") {
					t.Fatalf("wrong field validation: %v", err)
				}
				return
			}
			require.NoError(t, err)
			main, mainErr := cfg.Model.ImageTokenFallback()
			var summary int
			var summaryErr error
			if cfg.SummaryModel != nil {
				summary, summaryErr = cfg.SummaryModel.ImageTokenFallback()
			}
			if mainErr != nil || summaryErr != nil || main != tc.main || summary != tc.summary {
				t.Fatalf("wrong endpoint image token values: %d/%d, %v/%v", main, summary, mainErr, summaryErr)
			}
		})
	}
}
