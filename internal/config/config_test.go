package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func configFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	if strings.TrimSpace(content) == "{}" {
		content = ""
	}
	return rawConfigFile(t, "openviking: {base_url: http://viking.test, api_key: test}\n"+content, mode)
}
func rawConfigFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), DefaultPath)
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	require.NoError(t, os.Chmod(path, mode))
	return path
}

func TestLoadAllSettings(t *testing.T) {
	t.Setenv("FLASHCLAW_MODEL", "old-value")
	path := configFile(t, "telegram:\n  token: 'test:only'\n  chat_id: -1009876543210\n  user_id: 9876543210\n"+
		"providers: {test: {backend: openai-compatible, base_url: https://example.test/v1, api_key: test-key}}\nmodel: {ref: test/test-model}\n"+
		"storage:\n  db_path: /private/test.sqlite3\ncodex:\n  state_dir: /private/codex\n"+
		"tracing:\n  capture_content: true\n  endpoint: https://traces.example.invalid/api/public/otel/v1/traces\n  public_key: pk-test\n  secret_key: sk-test\n", 0600)
	got, err := Load(path)
	want := Config{
		ChatTokenBudget: 200_000,
		Telegram:        Telegram{Token: "test:only", ChatID: -1009876543210, UserID: 9876543210},
		Model:           Model{Ref: "test/test-model"},
		Providers:       map[string]Provider{"test": {Backend: "openai-compatible", BaseURL: "https://example.test/v1", APIKey: "test-key"}},
		OpenViking:      OpenViking{BaseURL: "http://viking.test", APIKey: "test"},
		Storage:         Storage{DBPath: "/private/test.sqlite3"},
		Codex:           Codex{StateDir: "/private/codex"},
		Tracing:         Tracing{CaptureContent: true, Endpoint: "https://traces.example.invalid/api/public/otel/v1/traces", PublicKey: "pk-test", SecretKey: "sk-test"},
	}
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestLoadTracingOutputs(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want []string
	}{
		{"capture_content: true", nil},
		{"outputs: []", []string{}},
		{"outputs: [local]", []string{"local"}},
		{"outputs: [local, langfuse]", []string{"local", "langfuse"}},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			cfg, err := Load(configFile(t, "tracing: {"+tc.yaml+"}", 0600))
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Tracing.Outputs)
		})
	}
}

func TestLoadCaptureRawBodies(t *testing.T) {
	for _, tc := range []struct {
		name, tracing string
		content, raw  bool
	}{
		{"omitted", "capture_content: true", true, false},
		{"explicit false", "capture_content: true, capture_raw_bodies: false", true, false},
		{"explicit true", "capture_content: true, capture_raw_bodies: true", true, true},
		{"content disabled", "capture_content: false, capture_raw_bodies: true", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(configFile(t, "tracing: {"+tc.tracing+"}", 0600))
			require.NoError(t, err)
			assert.Equal(t, tc.content, cfg.Tracing.CaptureContent)
			assert.Equal(t, tc.raw, cfg.Tracing.CaptureRawBodies)
		})
	}
}

func TestRequiresOpenVikingConfig(t *testing.T) {
	for _, spec := range []string{"{}", "openviking: {}", "openviking: {base_url: https://example.test}", "openviking: {base_url: file:///tmp/test, api_key: fixture}"} {
		_, err := Load(rawConfigFile(t, spec, 0600))
		require.ErrorContains(t, err, "openviking.")
	}
	_, err := Load(configFile(t, "memory: {enabled: false}", 0600))
	require.ErrorContains(t, err, "invalid YAML")
}

func TestLoadRejectsInvalidYAMLWithoutDisclosingValues(t *testing.T) {
	const secret = "never-print-this"
	const negative = "-789123456"
	for _, tt := range []struct{ name, content, message string }{
		{"unknown block", "# comment\n" + secret + ": true\n", "line 2: unknown top-level field"},
		{"wrong field", "telegram:\n  tokne: " + secret + "\n", "line 2: unknown field in telegram"},
		{"secret key name", "feishu:\n  " + secret + ": true\n", "line 2: unknown field in feishu"},
		{"unknown provider field", "providers:\n  " + secret + ": {future_option: true}\n", "line 2: unknown field in a providers entry"},
		{"wrong memory field", "memory:\n  enable: " + secret + "\n", "line 1: unknown top-level field"},
		{"retired trace archive", "tracing: {archive_dir: /fixture/archive, secret_key: " + secret + "}\n", "line 1: unknown field in tracing"},
		{"wrong type", "telegram:\n  user_id: " + secret + "\n", "line 2: invalid value type or range (expected an integer within range)"},
		{"custom list type", "telegram:\n  group_chat_ids:\n    - " + secret + "\n", "line 3, column 7: telegram.group_chat_ids entries must be integers"},
		{"duplicate field", "model:\n  " + secret + ": one\n  " + secret + ": two\n", "line 3: duplicate YAML key (first defined at line 2)"},
		{"syntax error", "model:\n  ref: [" + secret, "near line 1: incomplete or malformed YAML value"},
		{"budget not integer", "# comment\nchat_token_budget: '" + secret + "'\n", "line 2, column 20: chat_token_budget must be a positive integer within range"},
		{"budget overflow", "# comment\nchat_token_budget: 9223372036854775808\n", "line 2, column 20: chat_token_budget must be a positive integer within range"},
		{"negative budget", "# comment\nchat_token_budget: " + negative + "\n", "line 2, column 20: chat_token_budget must be positive"},
		{"model image tokens not integer", "# comment\nmodel:\n  image_tokens_per_image: '" + secret + "'\n", "line 3, column 27: model.image_tokens_per_image must be a nonnegative integer within range"},
		{"summary image tokens not integer", "# comment\nsummary_model:\n  image_tokens_per_image: '" + secret + "'\n", "line 3, column 27: summary_model.image_tokens_per_image must be a nonnegative integer within range"},
		{"negative model image bytes", "# comment\nmodel:\n  image_request_max_bytes: " + negative + "\n", "line 3, column 28: model.image_request_max_bytes must be nonnegative"},
		{"negative summary image bytes", "# comment\nsummary_model:\n  image_request_max_bytes: " + negative + "\n", "line 3, column 28: summary_model.image_request_max_bytes must be nonnegative"},
		{"unknown anchor", "model: *" + secret + "\n", "YAML syntax or structure error"},
		{"invalid custom tag", "telegram: {user_id: !" + secret + " 1}\n", "line 1: cannot decode YAML value"},
		{"multiple documents", "{}\n---\nmodel: " + secret + "\n", "exactly one YAML document (second document at line 2)"},
		{"several errors", "telegram:\n  " + secret + ": true\n  user_id: bogus\n", "line 2: unknown field in telegram; line 3: invalid value type or range"},
		{"empty", "# only a comment\n", "YAML mapping"},
		{"null", "null\n", "YAML mapping"},
		{"sequence", "- " + secret + "\n", "line 1: invalid value type or range (expected a YAML mapping)"},
		{"oversized", "# " + strings.Repeat(secret, maxFileSize/len(secret)+1), "64 KiB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "instance.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0600))
			_, err := Load(path)
			require.ErrorContains(t, err, tt.message)
			if tt.name != "oversized" {
				assert.ErrorContains(t, err, path)
			}
			// yaml.v3 can truncate a secret to its first seven bytes.
			assert.NotContains(t, err.Error(), secret[:7])
			assert.NotContains(t, err.Error(), negative)
			assert.NotContains(t, err.Error(), "9223372036854775808")
		})
	}
}

func TestLoadChecksPermissionsOnlyForSecrets(t *testing.T) {
	for _, content := range []string{"telegram: {token: never-print-this}", "providers: {test: {api_key: never-print-this}}",
		"tracing: {public_key: never-print-this}", "tracing: {secret_key: never-print-this}"} {
		for _, mode := range []os.FileMode{0644, 0640, 0700, 0400} {
			_, err := Load(configFile(t, content, mode))
			if assert.ErrorContains(t, err, "0600", "mode %o", mode) {
				assert.NotContains(t, err.Error(), "never-print-this", "mode %o: permission error disclosed a value", mode)
			}
		}
	}
	_, err := Load(configFile(t, "providers: {test: {backend: codex-oauth}}\nmodel: {ref: test/test-model}", 0644))
	require.ErrorContains(t, err, "0600")
}

func TestLoadOTLPHeaderPermissions(t *testing.T) {
	const spec = "tracing: {outputs: [otlp], headers: {X-Fixture: fixture-value}}"
	// Do not inject other credentials: the headers alone must trigger this check.
	_, err := Load(rawConfigFile(t, spec, 0644))
	require.EqualError(t, err, "configuration file with credentials must have mode 0600 (chmod 600)")
	_, err = Load(rawConfigFile(t, spec, 0600))
	require.ErrorContains(t, err, "openviking.base_url") // permission check passed; required section is absent
	cfg, err := Load(configFile(t, spec, 0600))
	require.NoError(t, err)
	assert.Equal(t, "fixture-value", cfg.Tracing.Headers["X-Fixture"])
}

func TestLoadRejectsMissingAndNonRegularFiles(t *testing.T) {
	dir := t.TempDir()
	_, err := Load(filepath.Join(dir, DefaultPath))
	require.ErrorContains(t, err, "not found")
	_, err = Load(dir)
	require.ErrorContains(t, err, "regular file")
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
				require.ErrorContains(t, err, tc.diagnostic)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(-987), got.Telegram.ChatID)
			require.True(t, slices.Equal(tc.want, []int64(got.Telegram.GroupChatIDs)), "group_chat_ids: want %v, got %v", tc.want, got.Telegram.GroupChatIDs)
		})
	}
}

func TestLoadImageRequestMaxBytes(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, wantError string
		main, summary         byteLimit
	}{
		{name: "omitted", yaml: "model: {ref: test/chat}\nsummary_model: {ref: test/summary}"},
		{name: "independent limits", yaml: "model: {ref: test/chat, image_request_max_bytes: 1024}\nsummary_model: {ref: test/summary, image_request_max_bytes: 2048}", main: 1024, summary: 2048},
		{name: "explicit zero", yaml: "model: {ref: test/chat, image_request_max_bytes: 0}\nsummary_model: {ref: test/summary, image_request_max_bytes: 0}"},
		{name: "negative primary", yaml: "model: {image_request_max_bytes: -1}", wantError: "model.image_request_max_bytes must be nonnegative"},
		{name: "negative summary", yaml: "summary_model: {image_request_max_bytes: -1}", wantError: "summary_model.image_request_max_bytes must be nonnegative"},
		{name: "fractional", yaml: "model: {image_request_max_bytes: 1.5}", wantError: "invalid YAML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(configFile(t, "providers: {test: {backend: codex-oauth}}\n"+tc.yaml, 0600))
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.main, cfg.Model.ImageRequestMaxBytes, "primary model image limit")
			require.NotNil(t, cfg.SummaryModel)
			require.Equal(t, tc.summary, cfg.SummaryModel.ImageRequestMaxBytes, "summary model image limit")
		})
	}
}

func TestImageTokensPerImageConfig(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, badField string
		main, summary        int
	}{
		{name: "missing", yaml: "model: {ref: test/chat}"},
		{name: "separate endpoints", yaml: "model: {ref: test/chat, image_tokens_per_image: 1200}\nsummary_model: {ref: test/summary, image_tokens_per_image: 850}", main: 1200, summary: 850},
		{name: "zero", yaml: "model: {ref: test/chat, image_tokens_per_image: 0}\nsummary_model: {ref: test/summary, image_tokens_per_image: 0}"},
		{name: "negative", yaml: "model: {image_tokens_per_image: -1}", badField: "model"},
		{name: "fractional", yaml: "summary_model: {image_tokens_per_image: 2.5}", badField: "summary_model"},
		{name: "quoted", yaml: "model: {image_tokens_per_image: '2'}", badField: "model"},
		{name: "null", yaml: "summary_model: {image_tokens_per_image: null}", badField: "summary_model"},
		{name: "huge", yaml: "model: {image_tokens_per_image: 18446744073709551616}", badField: "model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(configFile(t, "providers: {test: {backend: codex-oauth}}\n"+tc.yaml, 0600))
			if tc.badField != "" {
				require.Error(t, err)
				require.ErrorContains(t, err, tc.badField+".image_tokens_per_image must be a nonnegative integer within range")
				return
			}
			require.NoError(t, err)
			main, mainErr := cfg.Model.ImageTokenFallback()
			var summary int
			var summaryErr error
			if cfg.SummaryModel != nil {
				summary, summaryErr = cfg.SummaryModel.ImageTokenFallback()
			}
			require.NoError(t, mainErr, "primary model image tokens")
			require.NoError(t, summaryErr, "summary model image tokens")
			require.Equal(t, tc.main, main, "primary model image tokens")
			require.Equal(t, tc.summary, summary, "summary model image tokens")
		})
	}
}

func TestModelProviderMigration(t *testing.T) {
	for _, field := range []string{"model", "summary_model"} {
		t.Run(field, func(t *testing.T) {
			old := []byte(field + ": {backend: codex-oauth, name: fixture, reasoning_effort: low}\n")
			path := rawConfigFile(t, string(old), 0600)
			_, err := Load(path)
			require.ErrorContains(t, err, field+" uses the old model configuration")
			require.ErrorContains(t, err, "migrate flashclaw.yaml manually")
			untouched, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, old, untouched)
		})
	}
	const migrated = "providers: {fixture: {backend: codex-oauth}}\nmodel: {ref: fixture/model, reasoning_effort: high}\nsummary_model: {ref: fixture/model, reasoning_effort: low}\n"
	cfg, err := Load(configFile(t, migrated, 0600))
	require.NoError(t, err)
	assert.Equal(t, cfg.Model.Ref, cfg.SummaryModel.Ref)
	assert.Equal(t, "high", cfg.Model.ReasoningEffort)
	assert.Equal(t, "low", cfg.SummaryModel.ReasoningEffort)
	for _, field := range []string{"model", "summary_model"} {
		missing := strings.Replace(migrated, field+": {ref: fixture/", field+": {ref: missing/", 1)
		_, err := Load(configFile(t, missing, 0600))
		require.ErrorContains(t, err, field+".ref references an undefined provider")
	}
}

func TestMemoryModelInvalidConfig(t *testing.T) {
	const base = "providers: {p: {backend: codex-oauth}}\nmodel: {ref: p/chat}\nsummary_model: {ref: p/summary}\n"
	for _, tc := range []struct{ yaml, want string }{{"{}", "memory_model.ref"}, {"{ref: unknown/m}", "memory_model.ref references an undefined provider"}, {"{ref: p/m, image_request_max_bytes: -1}", "memory_model.image_request_max_bytes"}, {"{ref: p/m, image_tokens_per_image: -1}", "memory_model.image_tokens_per_image"}} {
		_, err := Load(configFile(t, base+"memory_model: "+tc.yaml+"\n", 0600))
		require.ErrorContains(t, err, tc.want)
	}
}

func TestArkIAMFieldsRequirePrivateConfiguration(t *testing.T) {
	for _, field := range []string{"access_key_id", "secret_access_key"} {
		t.Run(field, func(t *testing.T) {
			config := "providers: {ark: {backend: ark-agent-plan, " + field + ": fixture}}\nmodel: {ref: ark/chat}\n"
			_, err := Load(configFile(t, config, 0644))
			require.ErrorContains(t, err, "0600")
			assert.NotContains(t, err.Error(), "fixture")
		})
	}
}

func TestLoadChatTokenBudget(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       int64
	}{
		{"omitted", "{}", 200_000},
		{"configured", "chat_token_budget: 400000", 400_000},
		{"zero", "chat_token_budget: 0", 0},
		{"negative", "chat_token_budget: -1", 0},
		{"fractional", "chat_token_budget: 400000.5", 0},
		{"null", "chat_token_budget: null", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configFile(t, tc.yaml, 0600)
			cfg, err := Load(path)
			if tc.want == 0 {
				require.ErrorContains(t, err, "chat_token_budget must be")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.ChatTokenBudget)
		})
	}
}

func TestImageRequestTokenBudgetConfig(t *testing.T) {
	const base = "providers: {test: {backend: codex-oauth}}\nmodel:\n  ref: test/chat\n"
	for _, val := range []string{"", "0", "320000", "-1", "1.5", "'42'", "null", "9223372036854775808"} {
		t.Run(val, func(t *testing.T) {
			input := base
			if val != "" {
				input += "  image_request_token_budget: " + val + "\n"
			}
			cfg, err := Load(configFile(t, input, 0600))
			switch val {
			case "", "0", "320000":
				require.NoError(t, err)
				require.EqualValues(t, 200000, cfg.ChatTokenBudget)
				budget, err := cfg.Model.ImageInputBudget()
				require.NoError(t, err)
				if val == "320000" {
					require.EqualValues(t, 320000, budget)
				} else {
					require.Zero(t, budget)
				}
			default:
				require.ErrorContains(t, err, "model.image_request_token_budget must be a nonnegative integer within range")
			}
		})
	}
}
