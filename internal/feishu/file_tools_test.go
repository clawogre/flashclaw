package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

type fileToolResult struct {
	Content string
	Version string
	Error   string
}

func TestFeishuAuthorizedFileTurns(t *testing.T) {
	for _, group := range []bool{false, true} {
		chat := "oc_private"
		if group {
			chat = "oc_group"
		}
		t.Run(chat, func(t *testing.T) {
			ctx := t.Context()
			workspace, data := t.TempDir(), t.TempDir()
			const path = "media/inbound/fixture.txt"
			absolute := filepath.Join(workspace, path)
			telegramPath := filepath.Join(data, path)
			for file, content := range map[string]string{absolute: "original", telegramPath: "Telegram attachment fixture"} {
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
				require.NoError(t, os.WriteFile(file, []byte(content), 0600))
			}
			registry := tools.NewWithData(workspace, data)
			var telegramRead fileToolResult
			require.NoError(t, json.Unmarshal([]byte(registry.Execute(ctx, "read_file", fmt.Sprintf(`{"path":%q}`, path))), &telegramRead))
			require.Equal(t, "Telegram attachment fixture", telegramRead.Content)

			var originalVersion, updatedVersion string
			var requests int
			client := &http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req struct {
					Tools    []struct{ Function tools.Definition }
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, fmt.Errorf("decode fixture request: %w", err)
				}
				requests++
				var names []string
				for _, tool := range req.Tools {
					names = append(names, tool.Function.Name)
					for _, def := range registry.Definitions() {
						if def.Name == tool.Function.Name {
							assert.Equal(t, def.Description, tool.Function.Description)
							assert.JSONEq(t, string(def.Parameters), string(tool.Function.Parameters))
						}
					}
				}
				assert.ElementsMatch(t, []string{"read_file", "write_file", "load_skill", "query_shell", "do_nothing", "get_image", "import_image", "wait_for"}, names)
				for _, message := range req.Messages {
					assert.NotContains(t, message.Content, telegramRead.Content)
				}
				reply := func(body string) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				call := func(name, args string) (*http.Response, error) {
					encoded, _ := json.Marshal(args)
					return reply(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"file_call_%d","type":"function","function":{"name":%q,"arguments":%s}}]}}]}`, requests, name, encoded))
				}
				write := func(file, content, version string) string {
					return fmt.Sprintf(`{"path":%q,"content":%q,"overwrite":true,"expected_version":%q}`, file, content, version)
				}
				if requests == 1 {
					return call("read_file", fmt.Sprintf(`{"path":%q}`, path))
				}
				if len(req.Messages) == 0 {
					return nil, fmt.Errorf("fixture request has no messages")
				}
				last := req.Messages[len(req.Messages)-1]
				var result fileToolResult
				if last.Role != "tool" || json.Unmarshal([]byte(last.Content), &result) != nil {
					return nil, fmt.Errorf("fixture request has no file result")
				}
				switch requests {
				case 2:
					assert.Equal(t, "original", result.Content)
					assert.Regexp(t, `^[0-9a-f]{8}$`, result.Version)
					originalVersion = result.Version
					return call("write_file", write(absolute, "updated in Feishu", originalVersion))
				case 3:
					assert.Empty(t, result.Error)
					assert.Regexp(t, `^[0-9a-f]{8}$`, result.Version)
					updatedVersion = result.Version
					assert.NotEqual(t, originalVersion, updatedVersion)
					stale := registry.Execute(ctx, "write_file", write(absolute, "stale Telegram edit", originalVersion))
					assert.Contains(t, stale, "write conflict")
					return call("write_file", write(path, "stale Feishu edit", originalVersion))
				case 4:
					assert.Contains(t, result.Error, "write conflict")
					return call("read_file", fmt.Sprintf(`{"path":%q}`, absolute))
				case 5:
					assert.Equal(t, "updated in Feishu", result.Content)
					assert.Equal(t, updatedVersion, result.Version)
					return reply(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Synthetic file task complete"}}]}`)
				default:
					return nil, fmt.Errorf("unexpected fixture request %d", requests)
				}
			})}
			provider, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "File tool fixture", client)
			require.NoError(t, err)
			var progress, final string
			b := bot{
				cfg: fixtureConfig, history: testHistory(t, fixtureConfig), imageRoot: filepath.Join(t.TempDir(), "images"),
				model: provider, registry: registry, logger: zap.NewNop(),
				cards: &progressCards{},
				reply: func(_ context.Context, _ incoming, content string) error {
					final = content
					return nil
				},
			}
			b.cards.create = func(_ context.Context, source, text string) (string, error) {
				assert.Equal(t, "om_filefixture", source)
				progress = text
				return "om_fileprogress", nil
			}
			b.cards.update = func(_ context.Context, _, text string) error {
				progress = text
				return nil
			}
			q := newInbox(ctx, b.cfg, b.turn)
			defer q.close()
			receive := b.receiver(q)

			denied := fixtureEvent(t)
			fixtureGroup(denied.Event.Message)
			denied.Event.Message.MessageId = new("om_deniedfile")
			denied.Event.Sender.SenderId.OpenId = new("ou_other")
			require.NoError(t, receive(ctx, denied))
			unlisted := fixtureEvent(t)
			fixtureGroup(unlisted.Event.Message)
			unlisted.Event.Message.ChatId = new("oc_unlisted")
			unlisted.Event.Message.MessageId = new("om_unlistedfile")
			require.NoError(t, receive(ctx, unlisted))
			q.workers.Wait()
			require.Zero(t, requests)
			require.Empty(t, final)
			content, err := os.ReadFile(absolute)
			require.NoError(t, err)
			require.Equal(t, "original", string(content))

			evt := fixtureEvent(t)
			evt.Event.Message.ChatId = new(chat)
			evt.Event.Message.MessageId = new("om_filefixture")
			if group {
				fixtureGroup(evt.Event.Message)
				evt.Event.Message.Content = new(`{"text":"@_user_1 Edit the fixture"}`)
			}
			require.NoError(t, receive(ctx, evt))
			q.workers.Wait()
			assert.Equal(t, 5, requests)
			assert.Equal(t, richText("Synthetic file task complete"), final)
			assert.Contains(t, progress, turnprogress.ToolActivityLine("read_file", path))
			assert.Contains(t, progress, turnprogress.ToolActivityLine("write_file", path))
			assert.NotContains(t, progress, "updated in Feishu")
			content, err = os.ReadFile(absolute)
			require.NoError(t, err)
			assert.Equal(t, "updated in Feishu", string(content))
		})
	}
}

func TestFeishuFileCallRequiresCurrentScope(t *testing.T) {
	for _, scenario := range []string{"revoked group", "mismatched mapping", "missing mapping", "canceled turn", "canceled invocation", "nil registry"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := t.TempDir()
			history := testHistory(t, fixtureConfig)
			b := bot{history: history, registry: tools.New(dir)}
			scope := scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true})
			require.True(t, history.authorize(ctx, scope))
			key, err := history.writer.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			originalKey := key
			switch scenario {
			case "mismatched mapping":
				key, err = history.writer.ResolveFeishuKey(ctx, scopeFor(fixtureConfig, incoming{chat: "oc_private"}))
				require.NoError(t, err)
			case "missing mapping":
				key.ThreadID--
			case "nil registry":
				b.registry = nil
			}
			bound := tools.ForTurn(b.withFileTools(ctx, key, scope), nil)
			if scenario == "nil registry" {
				require.Nil(t, bound)
			} else {
				require.NotNil(t, bound)
				callCtx, cancelCall := context.WithCancel(t.Context())
				defer cancelCall()
				want := "file tool authorization unavailable in Feishu"
				switch scenario {
				case "revoked group":
					history.cfg.GroupChatIDs = nil
				case "canceled turn":
					cancel()
					want = "tool call canceled"
				case "canceled invocation":
					cancelCall()
					want = "tool call canceled"
				}
				var result fileToolResult
				output := bound.Execute(callCtx, "write_file", `{"path":"blocked.txt","content":"blocked","create":true}`).Output
				require.NoError(t, json.Unmarshal([]byte(output), &result))
				assert.Equal(t, want, result.Error)
			}
			require.NoFileExists(t, filepath.Join(dir, "blocked.txt"))
			if scenario == "missing mapping" {
				_, err := history.writer.LoadFeishuScope(t.Context(), key)
				require.Error(t, err)
				mappings, err := history.writer.ListFeishuMappings(t.Context(), scope.AppID, scope.UserOpenID, 0, 10)
				require.NoError(t, err)
				assert.Equal(t, []sqlite.FeishuMapping{{Key: originalKey, Scope: scope}}, mappings)
			}
		})
	}
}
