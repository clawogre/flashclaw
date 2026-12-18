package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/servicelog"
)

const fixtureVikingYAML = "openviking: {base_url: http://127.0.0.1:1, api_key: fixture}\n"

var fixtureViking = config.OpenViking{BaseURL: "http://127.0.0.1:1", APIKey: "fixture"}

func TestModelReasoningEffortConfig(t *testing.T) {
	for _, tc := range []struct{ backend, effort, wantError string }{
		{"codex-oauth", "xhigh", ""},
		{"codex-oauth", "not-a-level", "must be one of"},
		{"x-proxy", "low", ""},
		{"x-proxy", "not-a-level", "must be one of"},
		{"openai-compatible", "xhigh", "requires the codex-oauth, x-proxy or a-proxy backend"},
	} {
		t.Run(tc.backend+"/"+tc.effort, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, config.DefaultPath)
			baseURL, key := "", ""
			if tc.backend == "openai-compatible" {
				baseURL, key = "https://model.invalid/v1", "fixture"
			}
			body := fmt.Sprintf("providers: {test: {backend: %s, base_url: %q, api_key: %q}}\nmodel: {ref: test/test-model, reasoning_effort: %s}\n", tc.backend, baseURL, key, tc.effort)
			require.NoError(t, os.WriteFile(path, []byte(fixtureVikingYAML+body), 0600))
			cfg, err := config.Load(path)
			require.NoError(t, err)
			if cfg.Model.ReasoningEffort != tc.effort {
				t.Fatal("YAML reasoning effort was not loaded")
			}
			cfg.Codex.StateDir = filepath.Join(dir, "codex")
			provider, err := modelsFromConfig(cfg, "Test prompt.", nil, nil)
			if tc.wantError == "" {
				if _, ok := provider.Model.(*codex.Model); err != nil || !ok {
					t.Fatalf("expected a Codex model, got %T: %v", provider, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "not-a-level") {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
		})
	}
}

type dispatchTestTransport func(*http.Request) (*http.Response, error)

func (f dispatchTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDispatchRequiresDefaultYAMLForAllCommands(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	assert.Equal(t, "/root/flashclaw/data/", defaultDataDir)
	writeConfig(t, filepath.Join(root, config.DefaultPath), "unrecognized_legacy_fixture: true\n")
	t.Chdir(root)
	t.Setenv("FLASHCLAW_TELEGRAM_TOKEN", "legacy-value")
	t.Setenv("FLASHCLAW_DB_PATH", filepath.Join(root, "legacy.sqlite3"))
	t.Setenv("FLASHCLAW_CODEX_STATE_DIR", filepath.Join(root, "legacy-codex"))
	for _, args := range [][]string{nil, {"login"}} {
		err := dispatchWithDefaultDataDir(t.Context(), quietLogger(), args, io.Discard, data)
		assert.EqualError(t, err, fmt.Sprintf("configuration file not found: create %q", filepath.Join(data, config.DefaultPath)), "args %v: missing config should not fall back to the workspace or environment", args)
	}
	writeConfig(t, filepath.Join(data, config.DefaultPath), "codex: {state_dir: relative-path}\n")
	createPrompt(t, root)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "telegram.token"},
		{[]string{"login"}, "codex.state_dir must be an absolute path"},
	} {
		err := dispatchWithDefaultDataDir(t.Context(), quietLogger(), tt.args, io.Discard, data)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("args %v: wanted %q, got %v", tt.args, tt.want, err)
		}
	}
}

func TestDispatchRejectsRemovedStorageCommand(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	var help bytes.Buffer
	require.NoError(t, dispatch(t.Context(), quietLogger(), []string{"--help"}, &help))
	assert.NotContains(t, help.String(), "migrate-storage")
	err := dispatch(t.Context(), quietLogger(), []string{"--workspace", work, "--data-dir", data, "migrate-storage"}, io.Discard)
	assert.EqualError(t, err, usage)
	assert.NoDirExists(t, filepath.Join(data, "database"))
}

func TestDispatchBotValidatesIDsBeforeOpeningHistory(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	createPrompt(t, root)
	path := filepath.Join(data, config.DefaultPath)
	db := filepath.Join(root, "unused.sqlite3")
	for _, tt := range []struct {
		chat, user int64
		field      string
	}{
		{0, 5, "telegram.chat_id"},
		{-1009876543210, -5, "telegram.user_id"},
		{-1009876543210, 9876543210, "model.ref"},
	} {
		writeConfig(t, path, fmt.Sprintf("telegram: {token: fake, chat_id: %d, user_id: %d}\nstorage: {db_path: %q}\n", tt.chat, tt.user, db))
		err := dispatch(t.Context(), quietLogger(), []string{"--workspace", root, "--data-dir", data}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.field) {
			t.Errorf("wanted %q, got %v", tt.field, err)
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("configuration error should not create the database: %v", err)
	}
}

func TestHistoryPath(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	state := filepath.Join(root, "xdg")
	t.Setenv("FLASHCLAW_DB_PATH", "legacy-ignored.sqlite3")
	for _, tc := range []struct {
		name            string
		dbPath, dataDir string
		state, home     string
		want, wantError string
	}{
		{
			name:   "trimmed relative override takes priority",
			dbPath: " \tspecified.db\n", dataDir: data, state: state, home: root,
			want: "specified.db",
		},
		{
			name:   "explicit path without a data directory",
			dbPath: "explicit.sqlite3",
			want:   "explicit.sqlite3",
		},
		{
			name:   "data directory takes priority over XDG",
			dbPath: " \t", dataDir: data, state: state, home: root,
			want: filepath.Join(data, "database", "flashclaw.sqlite3"),
		},
		{
			name:  "absolute XDG state directory",
			state: state, home: root,
			want: filepath.Join(state, "flashclaw", "flashclaw.sqlite3"),
		},
		{
			name:  "relative XDG state directory falls back to home",
			state: "relative-path", home: root,
			want: filepath.Join(root, ".local", "state", "flashclaw", "flashclaw.sqlite3"),
		},
		{
			name:      "home directory unavailable",
			wantError: "set storage.db_path or provide a home directory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			t.Setenv("XDG_STATE_HOME", tc.state)
			got, err := historyPath(config.Storage{DBPath: tc.dbPath}, tc.dataDir)
			if tc.wantError != "" {
				require.EqualError(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func quietLogger() *zap.Logger {
	return zap.NewNop()
}

func writeConfig(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(fixtureVikingYAML+contents), 0600))
}

func createPrompt(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "prompts", "DEFAULT.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("Workspace fixture.\n"), 0600))
}

func TestDispatchWorkspaceRequiresPromptForBot(t *testing.T) {
	dir, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	writeConfig(t, filepath.Join(data, config.DefaultPath), "codex: {state_dir: relative-path}\n")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--workspace", dir, "--data-dir", data}, "missing prompts/DEFAULT.md"},
		{[]string{"--workspace", dir, "--data-dir", data, "login"}, "codex.state_dir must be an absolute path"},
		{[]string{"--config", filepath.Join(dir, config.DefaultPath)}, usage},
		{[]string{"--workspace", ""}, "requires a non-empty directory"},
		{[]string{"--workspace", dir, "--data-dir", ""}, "--data-dir requires a non-empty directory"},
	} {
		err := dispatch(t.Context(), quietLogger(), tt.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("args %v: wanted %q, got %v", tt.args, tt.want, err)
		}
	}
}

func TestDispatchUsesPrivateDataConfiguration(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	createPrompt(t, work)
	writeConfig(t, filepath.Join(work, config.DefaultPath), "unrecognized_legacy_fixture: true\n")
	args := []string{"--workspace", work, "--data-dir", data}
	for _, suffix := range [][]string{nil, {"login"}} {
		err := dispatch(t.Context(), quietLogger(), append(args, suffix...), io.Discard)
		assert.EqualError(t, err, fmt.Sprintf("configuration file not found: create %q", filepath.Join(data, config.DefaultPath)))
	}
	writeConfig(t, filepath.Join(data, config.DefaultPath), "providers: {test: {backend: codex-oauth}}\nmodel: {ref: test/test-model}\n")
	assert.ErrorContains(t, dispatch(t.Context(), quietLogger(), args, io.Discard), "telegram.token")
}

func TestDispatchLoginUsesSplitLayout(t *testing.T) {
	work, data, defaultData := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	require.NoError(t, os.Chmod(defaultData, 0700))
	t.Chdir(work)
	// A relative state path stops login locally after the YAML is read.
	writeConfig(t, filepath.Join(data, config.DefaultPath), "codex: {state_dir: relative-path}\n")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"bare command uses default rather than custom data", []string{"login"}, "configuration file not found"},
		{"service flags reach split config", []string{"--workspace", work, "--data-dir", data, "login"}, "codex.state_dir must be an absolute path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := dispatchWithDefaultDataDir(t.Context(), quietLogger(), tc.args, io.Discard, defaultData); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("login error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCLIRejectsRemovedAsk(t *testing.T) {
	const child = "FLASHCLAW_TEST_REMOVED_ASK_CHILD"
	if os.Getenv(child) == "1" {
		// Prevent network traffic if command validation regresses.
		http.DefaultTransport = dispatchTestTransport(func(*http.Request) (*http.Response, error) {
			panic("unknown command reached HTTP transport")
		})
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		return
	}

	root := t.TempDir()
	work, data := filepath.Join(root, "workspace"), filepath.Join(root, "private")
	createPrompt(t, work)
	require.NoError(t, os.Mkdir(data, 0700))
	db := filepath.Join(data, "history.sqlite3")
	cfg := fmt.Sprintf(`
providers: {test: {backend: openai-compatible, base_url: 'https://model.invalid/v1', api_key: test-key}}
model: {ref: test/test-model}
storage: {db_path: %q}
tracing:
  capture_content: true
  public_key: fixture-public
  secret_key: fixture-secret
  endpoint: https://127.0.0.1:1/api/public/otel/v1/traces
`, db)
	writeConfig(t, filepath.Join(work, config.DefaultPath), cfg)
	writeConfig(t, filepath.Join(data, config.DefaultPath), cfg)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"bare", []string{"ask"}},
		{"workspace", []string{"--workspace", work, "ask"}},
		{"data directory", []string{"--data-dir", data, "ask"}},
		{"split layout", []string{"--workspace", work, "--data-dir", data, "ask"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdin, writer, err := os.Pipe()
			require.NoError(t, err)
			defer stdin.Close()
			defer writer.Close() // Keep stdin open so a read blocks until the timeout.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestCLIRejectsRemovedAsk$", "--"}, tc.args...)...)
			cmd.Dir = work
			cmd.Env = append(cmd.Environ(), child+"=1")
			cmd.Stdin = stdin
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr

			err = cmd.Run()
			require.NoError(t, ctx.Err(), "command waited for stdin or startup")
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "stderr: %s", stderr.String())
			assert.Equal(t, 1, exit.ExitCode())
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), usage)
			workEntries, err := filepath.Glob(filepath.Join(work, "*"))
			require.NoError(t, err)
			assert.Equal(t, []string{filepath.Join(work, config.DefaultPath), filepath.Join(work, "prompts")}, workEntries)
			dataEntries, err := filepath.Glob(filepath.Join(data, "*"))
			require.NoError(t, err)
			assert.Equal(t, []string{filepath.Join(data, config.DefaultPath)}, dataEntries)
		})
	}
}

func TestDispatchServiceLog(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	var stderr bytes.Buffer
	args := []string{"--workspace", work, "--data-dir", data}
	logger := newLogger(&stderr)
	require.NoError(t, dispatch(t.Context(), logger, append(args, "--version"), io.Discard))
	logDir := filepath.Join(data, "log")
	assert.NoDirExists(t, logDir)

	err := dispatch(t.Context(), logger, args, io.Discard)
	require.ErrorContains(t, err, "configuration file not found")
	files, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	records, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.Contains(t, string(records), "configuration file not found")
	assert.Contains(t, stderr.String(), "configuration file not found")
	assert.NoDirExists(t, filepath.Join(work, "data"))

	blockedData := t.TempDir()
	require.NoError(t, os.Chmod(blockedData, 0700))
	blockedLog := filepath.Join(blockedData, "log")
	require.NoError(t, os.WriteFile(blockedLog, []byte("fixture"), 0600))
	err = dispatch(t.Context(), logger, []string{"--workspace", work, "--data-dir", blockedData}, io.Discard)
	var failure *servicelog.ActiveError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, blockedLog, failure.Path)
}
