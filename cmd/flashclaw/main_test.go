package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/memory"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
)

func TestSelectModelBackend(t *testing.T) {
	cfg := config.Model{Name: "test-model", BaseURL: "https://example.test/v1", APIKey: "test-key"}
	oauth := config.Codex{StateDir: filepath.Join(t.TempDir(), "credentials")}
	p, err := modelFromConfig(cfg, oauth, "Test prompt.", nil, nil)
	if _, ok := p.(*model.OpenAI); err != nil || !ok {
		t.Fatalf("default backend %T: %v", p, err)
	}
	cfg.Backend, cfg.BaseURL, cfg.APIKey = "codex-oauth", ":ignored", ""
	p, err = modelFromConfig(cfg, oauth, "Test prompt.", nil, nil)
	if _, ok := p.(*codex.Model); err != nil || !ok {
		t.Fatalf("Codex backend %T: %v", p, err)
	}
	cfg.Backend = "invalid"
	if p, err := modelFromConfig(cfg, oauth, "Test prompt.", nil, nil); p != nil || err == nil {
		t.Fatalf("invalid backend should not fall back: %T, %v", p, err)
	}
}

func TestModelReasoningEffortConfig(t *testing.T) {
	for _, tc := range []struct{ backend, effort, wantError string }{
		{"codex-oauth", "xhigh", ""},
		{"codex-oauth", "not-a-level", "must be one of"},
		{"openai-compatible", "xhigh", "requires the codex-oauth backend"},
	} {
		t.Run(tc.backend+"/"+tc.effort, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, config.DefaultPath)
			body := fmt.Sprintf("model: {backend: %s, name: test-model, reasoning_effort: %s}\n", tc.backend, tc.effort)
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))
			cfg, err := config.Load(path)
			require.NoError(t, err)
			if cfg.Model.ReasoningEffort != tc.effort {
				t.Fatal("YAML reasoning effort was not loaded")
			}
			provider, err := modelFromConfig(cfg.Model, config.Codex{StateDir: filepath.Join(dir, "codex")}, "Test prompt.", nil, nil)
			if tc.wantError == "" {
				if _, ok := provider.(*codex.Model); err != nil || !ok {
					t.Fatalf("expected a Codex model, got %T: %v", provider, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "not-a-level") {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
		})
	}
}

func TestDispatchAsk(t *testing.T) {
	t.Run("YAML without Telegram or fallback", testDispatchAskUsesYAMLWithoutTelegramOrFallback)
	t.Run("write outside the workspace", testDispatchAskWritesOutsideWorkspace)
	t.Run("workspace memory", testDispatchAskWorkspaceMemory)
}

func testDispatchAskUsesYAMLWithoutTelegramOrFallback(t *testing.T) {
	root := t.TempDir()
	db := filepath.Join(root, "db", "history.sqlite3")
	creds := filepath.Join(root, "credentials")
	selected := filepath.Join(root, "selected")
	createPrompt(t, selected)
	path := filepath.Join(selected, config.DefaultPath)
	t.Setenv("FLASHCLAW_MODEL_BACKEND", "openai-compatible")
	t.Setenv("FLASHCLAW_CODEX_STATE_DIR", "invalid-legacy-path")
	t.Setenv("FLASHCLAW_DB_PATH", filepath.Join(root, "legacy.sqlite3"))
	writeConfig(t, path, fmt.Sprintf("model: {backend: codex-oauth, name: test-model, api_key: unused-key}\nstorage: {db_path: %q}\ncodex: {state_dir: %q}\n", db, creds))
	var out bytes.Buffer
	err := dispatch(t.Context(), quietLogger(), []string{"--workspace", selected, "ask"}, strings.NewReader("hi"), &out)
	if !errors.Is(err, codex.ErrLoginRequired) || out.Len() != 0 {
		t.Fatalf("expected login error without any output, got %q, %v", out.String(), err)
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatalf("YAML-selected database was not opened: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "legacy.sqlite3")); !os.IsNotExist(err) {
		t.Fatalf("legacy database should not be used: %v", err)
	}
}

func testDispatchAskWritesOutsideWorkspace(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	createPrompt(t, workspace)
	const prompt = "\tWorkspace fixture.\r\n  "
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "prompts", "DEFAULT.md"), []byte(prompt), 0600))
	const skillBody = "Private ask fixture body."
	const skillMetadata = `[{"name":"note-helper","description":"Synthetic note helper."}]`
	skillDir := filepath.Join(workspace, "skills", "note-helper")
	require.NoError(t, os.MkdirAll(skillDir, 0700))
	writeConfig(t, filepath.Join(skillDir, "SKILL.md"), "---\nname: note-helper\ndescription: Synthetic note helper.\n---\n"+skillBody)
	target := filepath.Join(root, "note.txt")
	require.NoError(t, os.WriteFile(target, []byte("abc"), 0600))
	var requests atomic.Int32
	const baseURL = "https://model.invalid/v1"
	const secondReply = "Done\n\n" + `<!-- flashclaw:attach {"kind":"document","path":"media/outbound/report.txt"} -->`
	handle := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != baseURL+"/chat/completions" {
			t.Error("CLI used an unexpected endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
				ToolCalls  []struct {
					ID       string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			} `json:"messages"`
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Errorf("read model request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if first := req.Messages[0]; first.Role != "system" || !strings.HasPrefix(first.Content, prompt+"\n\n") ||
			!strings.HasSuffix(first.Content, "\n"+skillMetadata) || strings.Contains(first.Content, skillBody) {
			t.Errorf("CLI system prompt = %q, want exact workspace prefix followed by skill metadata", first.Content)
		}
		for _, tool := range req.Tools {
			switch tool.Function.Name {
			case "ask_question", "send_telegram_media", "wait_for", "list_skills":
				t.Errorf("CLI advertised %q", tool.Function.Name)
			}
		}
		var response string
		switch request := requests.Add(1); request {
		case 1:
			response = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
				{"id":"write","type":"function","function":{"name":"write_file",
				"arguments":"{\"path\":\"../note.txt\",\"content\":\"updated\",\"overwrite\":true,\"expected_version\":\"ba7816bf\"}"}}
			]}}]}`
		case 2, 3:
			if n := len(req.Messages); n != 4 && n != 6 {
				t.Fatalf("ask sent %d messages", n)
			}
			if requests.Load() == 3 && (len(req.Messages) != 6 || req.Messages[4].Content != "Done" || req.Messages[5].Content != "What changed?") {
				t.Fatal("second ask lost the saved turn or put its history out of order")
			}
			call := req.Messages[2]
			if call.Role != "assistant" || len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != "write" || call.ToolCalls[0].Function.Name != "write_file" ||
				!strings.Contains(call.ToolCalls[0].Function.Arguments, `"expected_version":"ba7816bf"`) {
				t.Fatal("CLI request lost the original tool call")
			}
			resultMessage := req.Messages[3]
			var result struct{ Version string }
			if err := json.Unmarshal([]byte(resultMessage.Content), &result); err != nil || resultMessage.Role != "tool" || resultMessage.ToolCallID != "write" || len(result.Version) != 8 {
				t.Errorf("write result not replayed: %+v, %v", resultMessage, err)
			}
			reply := "Done"
			if request == 3 {
				reply = secondReply
			}
			response = fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, reply)
		default:
			t.Error("unexpected additional model request")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, err := io.WriteString(w, response); err != nil {
			t.Error(err)
		}
	})
	transport := http.DefaultTransport
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		rec := httptest.NewRecorder()
		handle.ServeHTTP(rec, r)
		return rec.Result(), nil
	})
	t.Cleanup(func() { http.DefaultTransport = transport })

	db := filepath.Join(root, "db", "history.sqlite3")
	writeConfig(t, filepath.Join(workspace, config.DefaultPath), fmt.Sprintf("model: {name: test-model, base_url: %q, api_key: test-key}\nstorage: {db_path: %q}\nmemory: {enabled: false}\n", baseURL, db))
	var out bytes.Buffer
	if err := dispatch(t.Context(), quietLogger(), []string{"--workspace", workspace, "ask"}, strings.NewReader("Update the note."), &out); err != nil || out.String() != "Done\n" {
		t.Fatalf("ask output = %q, %v", out.String(), err)
	}
	out.Reset()
	if err := dispatch(t.Context(), quietLogger(), []string{"--workspace", workspace, "ask"}, strings.NewReader("What changed?"), &out); err != nil || out.String() != secondReply+"\n" {
		t.Fatalf("second ask output = %q, %v", out.String(), err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "updated" || requests.Load() != 3 {
		t.Fatalf("file outside the workspace = %q, %v, requests = %d", data, err, requests.Load())
	}
}

func testDispatchAskWorkspaceMemory(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		wantMemory    bool
	}{
		{"enabled by default", "", true},
		{"explicitly disabled", "memory: {enabled: false}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			createPrompt(t, workspace)
			const note = "Prefer replies in Markdown."
			require.NoError(t, os.Mkdir(filepath.Join(workspace, "memory"), 0700))
			writeConfig(t, filepath.Join(workspace, "memory", "MEMORY.md"), note+"\n")
			db := filepath.Join(workspace, "db", "history.sqlite3")
			writeConfig(t, filepath.Join(workspace, config.DefaultPath), fmt.Sprintf("model: {name: test-model, base_url: 'https://model.invalid/v1', api_key: test-key}\nstorage: {db_path: %q}\n%s", db, tc.setting))

			transport := http.DefaultTransport
			http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req struct{ Messages []conversation.Message }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				var hasInstructions, hasReference bool
				for _, msg := range req.Messages {
					hasInstructions = hasInstructions || (msg.Role == "system" && strings.Contains(msg.Content, memory.ChatInstructions))
					hasReference = hasReference || (msg.Role == "assistant" && strings.Contains(msg.Content, note))
				}
				if hasInstructions != tc.wantMemory || hasReference != tc.wantMemory {
					t.Errorf("memory instructions = %t, reference = %t; want both %t", hasInstructions, hasReference, tc.wantMemory)
				}
				w := httptest.NewRecorder()
				_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"OK"}}]}`)
				return w.Result(), nil
			})
			t.Cleanup(func() { http.DefaultTransport = transport })
			require.NoError(t, dispatch(t.Context(), quietLogger(), []string{"--workspace", workspace, "ask"}, strings.NewReader("Hi"), io.Discard))
			if _, err := os.Stat(filepath.Join(workspace, "data", "memory")); !os.IsNotExist(err) {
				t.Fatalf("ask must not start a memory queue: %v", err)
			}
		})
	}
}

type dispatchTestTransport func(*http.Request) (*http.Response, error)

func (f dispatchTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDispatchRequiresDefaultYAMLForAllCommands(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("FLASHCLAW_TELEGRAM_TOKEN", "legacy-value")
	t.Setenv("FLASHCLAW_DB_PATH", filepath.Join(root, "legacy.sqlite3"))
	t.Setenv("FLASHCLAW_CODEX_STATE_DIR", filepath.Join(root, "legacy-codex"))
	for _, args := range [][]string{nil, {"login"}, {"ask"}} {
		err := dispatch(t.Context(), quietLogger(), args, strings.NewReader("hi"), io.Discard)
		assert.ErrorContains(t, err, "configuration file not found", "args %v: missing config should not fall back to the environment, got %v", args, err)
	}
	writeConfig(t, config.DefaultPath, "codex: {state_dir: relative-path}\n")
	createPrompt(t, root)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "telegram.token"},
		{[]string{"login"}, "codex.state_dir must be an absolute path"},
		{[]string{"ask"}, "requires an absolute storage.db_path"},
	} {
		err := dispatch(t.Context(), quietLogger(), tt.args, strings.NewReader("hi"), io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("args %v: wanted %q, got %v", tt.args, tt.want, err)
		}
	}
}

func TestDispatchBotValidatesIDsBeforeOpeningHistory(t *testing.T) {
	root := t.TempDir()
	createPrompt(t, root)
	path := filepath.Join(root, config.DefaultPath)
	db := filepath.Join(root, "unused.sqlite3")
	for _, tt := range []struct {
		chat, user int64
		field      string
	}{
		{0, 5, "telegram.chat_id"},
		{-1009876543210, -5, "telegram.user_id"},
		{-1009876543210, 9876543210, "model.base_url"},
	} {
		writeConfig(t, path, fmt.Sprintf("telegram: {token: fake, chat_id: %d, user_id: %d}\nstorage: {db_path: %q}\n", tt.chat, tt.user, db))
		err := dispatch(t.Context(), quietLogger(), []string{"--workspace", root}, strings.NewReader(""), io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.field) {
			t.Errorf("wanted %q, got %v", tt.field, err)
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("configuration error should not create the database: %v", err)
	}
}

func TestHistoryPathKeepsXDGDefault(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", "relative-path")
	t.Setenv("FLASHCLAW_DB_PATH", "legacy-ignored.sqlite3")
	for _, tt := range []struct {
		cfg  config.Storage
		want string
	}{
		{config.Storage{}, filepath.Join(root, ".local", "state", "flashclaw", "history.sqlite3")},
		{config.Storage{DBPath: "explicit.sqlite3"}, "explicit.sqlite3"},
	} {
		got, err := historyPath(tt.cfg)
		if err != nil || got != tt.want {
			t.Errorf("wanted %q, got %q, %v", tt.want, got, err)
		}
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg"))
	if got, err := historyPath(config.Storage{}); err != nil || got != filepath.Join(root, "xdg", "flashclaw", "history.sqlite3") {
		t.Fatalf("XDG history path: %q, %v", got, err)
	}
}

func quietLogger() *zap.Logger {
	return zap.NewNop()
}

func writeConfig(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
}

func createPrompt(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "prompts", "DEFAULT.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("Workspace fixture.\n"), 0600))
}

func TestDispatchWorkspaceRequiresPromptOnlyForModelCommands(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, config.DefaultPath), "codex: {state_dir: relative-path}\n")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--workspace", dir}, "missing prompts/DEFAULT.md"},
		{[]string{"--workspace", dir, "ask"}, "missing prompts/DEFAULT.md"},
		{[]string{"--workspace", dir, "login"}, "codex.state_dir must be an absolute path"},
		{[]string{"--config", filepath.Join(dir, config.DefaultPath)}, usage},
		{[]string{"--workspace", ""}, "requires a non-empty directory"},
	} {
		err := dispatch(t.Context(), quietLogger(), tt.args, strings.NewReader("hi"), io.Discard)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("args %v: wanted %q, got %v", tt.args, tt.want, err)
		}
	}
}

func TestDispatchUsesPrivateDataConfigurationAndKeepsAskDBExplicit(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	createPrompt(t, work)
	writeConfig(t, filepath.Join(work, config.DefaultPath), "unrecognized_legacy_fixture: true\n")
	args := []string{"--workspace", work, "--data-dir", data}
	if err := dispatch(t.Context(), quietLogger(), args, strings.NewReader("hi"), io.Discard); err == nil || !strings.Contains(err.Error(), "configuration file not found") {
		t.Fatalf("split mode must not fall back to workspace config: %v", err)
	}
	writeConfig(t, filepath.Join(data, config.DefaultPath), "model: {backend: codex-oauth, name: test-model}\n")
	if err := dispatch(t.Context(), quietLogger(), append(args, "ask"), strings.NewReader("hi"), io.Discard); err == nil || !strings.Contains(err.Error(), "requires an absolute storage.db_path") {
		t.Fatalf("ask must not open the bot database implicitly: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "database")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid command created database state: %v", err)
	}
	want := filepath.Join(data, "database", "history.sqlite3")
	if got, err := botHistoryPath(config.Storage{}, data); err != nil || got != want {
		t.Fatalf("default database path = %q, %v, want %q", got, err, want)
	}
	if got, err := botHistoryPath(config.Storage{DBPath: "specified.db"}, data); err != nil || got != "specified.db" {
		t.Fatalf("custom database path changed: %q, %v", got, err)
	}
}

func TestDispatchLoginUsesSplitLayout(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(data, 0700))
	t.Chdir(work)
	// A relative state path stops login locally after the YAML is read.
	writeConfig(t, filepath.Join(data, config.DefaultPath), "codex: {state_dir: relative-path}\n")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"bare command misses split config", []string{"login"}, "configuration file not found"},
		{"service flags reach split config", []string{"--workspace", work, "--data-dir", data, "login"}, "codex.state_dir must be an absolute path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := dispatch(t.Context(), quietLogger(), tc.args, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("login error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDispatchAskPreservesProviderDiagnostic(t *testing.T) {
	workspace := t.TempDir()
	createPrompt(t, workspace)
	const key = "opaque-cli-fixture"
	const body = "{ \"api_key\": \"" + key + "\", \"message\": \"Bearer synthetic-fixture\" }\n"
	db := filepath.Join(workspace, "db", "history.sqlite3")
	writeConfig(t, filepath.Join(workspace, config.DefaultPath), fmt.Sprintf(
		"model: {name: test-model, base_url: 'https://model.invalid/v1', api_key: %q}\nstorage: {db_path: %q}\nmemory: {enabled: false}\ntracing: {capture_content: false}\n", key, db))
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		assert.Equal(t, "model.invalid", r.URL.Host)
		assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, body)
		return w.Result(), nil
	})
	var out bytes.Buffer
	err := dispatch(t.Context(), quietLogger(), []string{"--workspace", workspace, "ask"}, strings.NewReader("fixture question"), &out)
	require.EqualError(t, err, "model HTTP status 503: "+body)
	assert.Empty(t, out.String())
}
