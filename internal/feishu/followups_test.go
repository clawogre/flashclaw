package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

const followUpProgressLine = "↪️ 已接入补充"

func TestFeishuActiveFollowUpCheckpoints(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		for _, tc := range []struct {
			name                      string
			group, timer, wait, shell bool
		}{
			{name: "private message"},
			{name: "group message", group: true},
			{name: "private message with earlier shell wake", shell: true},
			{name: "group message with earlier shell wake", group: true, shell: true},
			{name: "standalone timer", group: true, timer: true},
			{name: "standalone timer wait", timer: true, wait: true},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					supplement := "Use violet instead"
					if tc.group && !tc.shell && !tc.timer {
						supplement = strings.Repeat("日志😀\n", 1700) + supplement
					}
					encoded, err := json.Marshal(supplement)
					require.NoError(t, err)
					wireText := string(encoded[1 : len(encoded)-1])
					const answer = "The answer is violet"
					ctx := t.Context()
					store, channels := storetest.Open(t, t.TempDir())
					initial, next := fixtureEvent(t), fixtureEvent(t)
					body := supplement
					if tc.group {
						fixtureGroup(initial.Event.Message)
						fixtureGroup(next.Event.Message)
						body = "@_user_1 " + body
					}
					next.Event.Message.MessageId = new("om_follow")
					content, err := json.Marshal(map[string]string{"text": body})
					require.NoError(t, err)
					next.Event.Message.Content = new(string(content))
					in, ok := accept(fixtureConfig, initial)
					require.True(t, ok)
					scope := scopeFor(fixtureConfig, in)
					bound := bindFeishuFixture(t, channels, scope)
					key := bound.Key
					mapping := feishuMapping{Key: key, Scope: scope}
					if tc.timer {
						mapping = setTickerFixture(t, store, scope, tickerHandoffDue)
						fireHandoffFixture(t, store, mapping)
					}

					var removals int
					var requests int
					transport := skillTransport(func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						data, err := io.ReadAll(r.Body)
						if err != nil {
							return nil, err
						}
						requests++
						switch requests {
						case 1:
							assert.NotContains(t, string(data), wireText)
							if tc.timer {
								assert.Contains(t, string(data), "platform-generated")
							}
							if tc.wait {
								return followUpToolResponse(backend, "wait_for", `{"seconds":60}`, false), nil
							}
							return followUpToolResponse(backend, "manage_ticker", `{"action":"list"}`, true), nil
						case 2:
							var request struct {
								Messages []struct {
									Role    string
									Content json.RawMessage
								}
								Input []struct {
									Role    string
									Content json.RawMessage
								}
							}
							if assert.NoError(t, json.Unmarshal(data, &request)) {
								items := append(request.Messages, request.Input...)
								if assert.NotEmpty(t, items) {
									if tc.shell {
										if !assert.GreaterOrEqual(t, len(items), 2) {
											return nil, errors.New("missing correction or shell input")
										}
										completion := items[len(items)-1]
										assert.Equal(t, "user", completion.Role)
										assert.Contains(t, string(completion.Content), liveShellHeading)
										items = items[:len(items)-1]
									}
									last := items[len(items)-1]
									assert.Equal(t, "user", last.Role)
									assert.Contains(t, string(last.Content), wireText)
								}
							}
							if tc.wait {
								assert.Contains(t, string(data), "follow_up")
							} else {
								assert.Contains(t, string(data), "tickers")
								assert.NotContains(t, string(data), "skipped: newer user input")
							}
							if backend == "codex" {
								return followUpCodexResponse([]map[string]any{{
									"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": answer}},
								}}), nil
							}
							return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"`+answer+`"}}]}`), nil
						default:
							return nil, errors.New("unexpected extra model request")
						}
					})
					provider := followUpFixtureProvider(t, backend, transport)
					toolEntered, releaseTool := make(chan struct{}), make(chan struct{})
					release := sync.OnceFunc(func() { close(releaseTool) })
					posts := make(chan string, 4)
					reactions := make(chan string, 4)
					var creates, updates []string
					recordCard := func(content string) (string, error) {
						creates = append(creates, content)
						return "om_card", nil
					}
					b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
						model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
							conversation.ReportReasoningSummary(ctx, "existing progress")
							return provider.Complete(tools.WithExecutionObserver(ctx, func(_ string, args string) func() {
								if !strings.Contains(args, "remove") {
									close(toolEntered)
									if !tc.wait {
										<-releaseTool
									}
								} else {
									removals++
								}
								return func() {}
							}), messages)
						}),
						reply: func(_ context.Context, in incoming, content string) error {
							assert.Equal(t, "om_first", in.id)
							posts <- content
							return nil
						},
						timerPost: func(_ context.Context, chat, _, content string) error {
							assert.True(t, tc.timer)
							assert.Equal(t, scope.ChatID, chat)
							posts <- content
							return nil
						},
						react: func(ctx context.Context, id string) {
							if id == "om_follow" {
								turns, err := bound.History.NewestTurns(ctx, key, 0, 1<<63-1, 2)
								if assert.NoError(t, err) && assert.Len(t, turns, 1) {
									assert.Contains(t, turns[0].User, "\n\n"+supplement)
								}
							}
							reactions <- id
						},
						cards: &progressCards{
							create: func(_ context.Context, _, source string, _ int, content string) (string, error) {
								assert.Equal(t, "om_first", source)
								return recordCard(content)
							},
							createTimer: func(_ context.Context, chat, _, content string) (string, error) {
								assert.Equal(t, scope.ChatID, chat)
								return recordCard(content)
							},
							update: func(_ context.Context, id, content string) error {
								assert.Equal(t, "om_card", id)
								updates = append(updates, content)
								return nil
							},
						},
					}
					q := newInbox(ctx, b.cfg, b.turn)
					q.handleTimer = b.timerTurn
					q.handleShell = b.shellCompletionTurn
					defer q.close()
					defer release()
					submit := b.receiver(q)
					if tc.timer {
						require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: mapping}))
					} else {
						require.NoError(t, submit(ctx, initial))
					}
					select {
					case <-toolEntered:
					case <-time.After(5 * time.Second):
						t.Fatal("model did not start the fixture tool")
					}
					time.Sleep(progressInterval)
					synctest.Wait()
					require.Len(t, creates, 1)
					assert.NotContains(t, creates[0], followUpProgressLine)
					if tc.shell {
						seedPendingFeishuShell(t, store, mapping, "completed")
						require.True(t, q.tryAdmitShellCompletion(ctx, mapping))
					}
					before := time.Now()
					require.NoError(t, submit(ctx, next))
					require.NoError(t, submit(ctx, next))
					if !tc.wait {
						synctest.Wait()
						assert.Equal(t, 1, requests)
						assert.Empty(t, updates)
						assert.Empty(t, posts)
						if tc.timer {
							assert.Empty(t, reactions)
						} else {
							assert.Len(t, reactions, 1)
						}
					}
					release()
					q.workers.Wait()
					if tc.wait {
						assert.Equal(t, before, time.Now())
					}
					require.NoError(t, submit(ctx, next))
					q.workers.Wait()
					assert.Equal(t, 2, requests)
					if !tc.wait {
						assert.Equal(t, 1, removals)
					}
					require.Len(t, posts, 1)
					assert.Equal(t, richText(answer), <-posts)
					require.Len(t, creates, 2)
					assert.Equal(t, 1, strings.Count(creates[1], followUpProgressLine))
					assert.NotContains(t, creates[1], "existing progress")
					assert.NotContains(t, creates[1], "Use violet instead")
					for _, update := range updates {
						assert.NotContains(t, update, followUpProgressLine)
					}
					if !tc.timer {
						require.Len(t, reactions, 2)
						assert.Equal(t, "om_first", <-reactions)
					}
					require.Len(t, reactions, 1)
					assert.Equal(t, "om_follow", <-reactions)

					turns := handoffFixtureTurns(t, store, mapping)
					require.Len(t, turns, 1)
					if tc.shell {
						rows, err := store.History(ctx, resolveFixtureScope(t, store, scope), 0, turns[0].ID, 2)
						require.NoError(t, err)
						require.Len(t, rows, 1)
						assert.Equal(t, turns[0].ID, rows[0].ID)
						var inputs []sqlite.Step
						for _, step := range rows[0].Steps {
							if step.Kind == "input" {
								inputs = append(inputs, step)
							}
						}
						require.Len(t, inputs, 3)
						assert.Equal(t, "user", inputs[0].Source)
						assert.Equal(t, in.text, inputs[0].Body)
						assert.Equal(t, "user", inputs[1].Source)
						assert.Equal(t, supplement, inputs[1].Body)
						assert.Equal(t, "shell_completion", inputs[2].Source)
						assert.JSONEq(t, `{"events":`+fixtureShellData+`}`, string(inputs[2].Metadata))
						assert.True(t, strings.HasPrefix(inputs[2].Body, pastShellHeading+"\n"), "unexpected shell history: %q", inputs[2].Body)
						assert.NotContains(t, turns[0].User, liveShellHeading)
					} else {
						assert.True(t, strings.HasSuffix(turns[0].User, "\n\n"+supplement), "unexpected turn input: %s", turns[0].User)
					}
					assert.Equal(t, answer, turns[0].Assistant)
					require.Len(t, turns[0].ToolRounds, 1)
					calls := turns[0].ToolRounds[0].Calls
					if tc.wait {
						require.Len(t, calls, 1)
						assert.JSONEq(t, `{"reason":"follow_up"}`, calls[0].HistoryResult())
					} else {
						require.Len(t, calls, 2)
						assert.Contains(t, calls[0].HistoryResult(), "tickers")
						assert.NotContains(t, calls[1].HistoryResult(), "skipped: newer user input")
						assert.NotEmpty(t, calls[1].HistoryResult())
					}
				})
			})
		}
	}
}

func TestFeishuImageFollowUpBatch(t *testing.T) {
	for _, tc := range []struct {
		backend string
		missing bool
	}{{"openai", false}, {"codex", false}, {"openai", true}} {
		name := tc.backend
		if tc.missing {
			name += "-missing"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			initial := fixtureEvent(t)
			fixtureGroup(initial.Event.Message)
			in, ok := accept(fixtureConfig, initial)
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			bound := bindFeishuFixture(t, channels, scope)
			mapping := feishuMapping{Key: bound.Key, Scope: scope}
			var pngBody bytes.Buffer
			require.NoError(t, png.Encode(&pngBody, image.NewNRGBA(image.Rect(0, 0, 3, 3))))
			api := lark.NewClient(fixtureConfig.AppID, fixtureConfig.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
						return imageLookupResponse(syntheticImageToken), nil
					case "/open-apis/im/v1/messages/om_followImage/resources/img_v3_fixture":
						if tc.missing {
							return fixtureResponse(http.StatusNotFound, `{"code":230001}`), nil
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(pngBody.Bytes()))}, nil
					default:
						return nil, errors.New("unexpected image request")
					}
				}))))
			entered, proceed := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(proceed) })
			var requests int
			provider := followUpFixtureProvider(t, tc.backend, skillTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				requests++
				data, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if requests == 1 {
					close(entered)
					select {
					case <-proceed:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return followUpToolResponse(tc.backend, "manage_ticker", `{"action":"list"}`, false), nil
				}
				if requests != 2 {
					return nil, errors.New("unexpected additional model request")
				}
				var envelope struct {
					Messages, Input []struct {
						Role    string
						Content json.RawMessage
					}
				}
				if err := json.Unmarshal(data, &envelope); err != nil {
					return nil, err
				}
				var inputs []string
				for _, item := range append(envelope.Messages, envelope.Input...) {
					if item.Role == "user" {
						inputs = append(inputs, string(item.Content))
					}
				}
				if assert.GreaterOrEqual(t, len(inputs), 4) {
					tail := inputs[len(inputs)-3:]
					assert.Contains(t, tail[0], "Read the center pixel")
					assert.Contains(t, tail[1], "飞书入站文件")
					assert.Contains(t, tail[2], "After the file")
					if tc.missing {
						assert.Contains(t, tail[0], followUpMissingImage)
						assert.NotContains(t, tail[0], "data:image/")
					} else {
						assert.Contains(t, tail[0], "data:image/png;base64,")
						assert.NotContains(t, tail[0], followUpMissingImage)
					}
				}
				if tc.backend == "codex" {
					return followUpCodexResponse([]map[string]any{{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "Seen"}}}}), nil
				}
				return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Seen"}}]}`), nil
			}))
			notices := make(chan string, 3)
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), model: provider,
				images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
				reply: func(_ context.Context, source incoming, body string) error {
					if source.id == "om_followImage" {
						notices <- assertSingleMarkdownPost(t, body)
					}
					return nil
				},
			}
			q := newInbox(ctx, b.cfg, b.turn)
			q.downloads = make(map[feishuScope]*inboundfiles.Scope)
			q.fetchFile = func(ctx context.Context, _ feishuScope, _ incoming, _ int) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			}
			defer q.close()
			defer release()
			submit := b.receiver(q)
			require.NoError(t, submit(ctx, initial))
			receive(t, entered)
			post := fixtureImagePost(t, postAt, postCaption, postImg)
			post.Event.Message.MessageId = new("om_followImage")
			require.NoError(t, submit(ctx, post))
			require.NoError(t, q.submit(ctx, incoming{chat: in.chat, id: "om_followFile", group: true, fileBody: new(`{"file_name":"fixture.txt"}`)}))
			require.NoError(t, submit(ctx, questionTextEvent(t, in.group, in.chat, "om_followText", "", "After the file")))
			release()
			q.workers.Wait()
			require.Equal(t, 2, requests)
			turns := handoffFixtureTurns(t, store, mapping)
			require.Len(t, turns, 1)
			assert.Contains(t, turns[0].User, "After the file")
			if tc.missing {
				assert.Empty(t, turns[0].ImageIDs)
				assert.Len(t, notices, 1)
				assert.Contains(t, receive(t, notices), "正文图片未收到")
			} else {
				require.Len(t, turns[0].Inputs, 4)
				assert.Contains(t, turns[0].Inputs[1].Text, "Read the center pixel")
				assert.Len(t, turns[0].Inputs[1].ImageIDs, 1)
				assert.Equal(t, 1, turns[0].Inputs[1].AfterToolRounds)
				assert.Contains(t, turns[0].Inputs[2].Text, "飞书入站文件")
				assert.Contains(t, turns[0].Inputs[3].Text, "After the file")
				assert.Empty(t, notices)
			}
		})
	}
}

func TestFeishuImageFollowUpCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	l := &lane{waiting: []laneWork{
		{message: incoming{id: "om_image", image: true, privateAuthorized: true}},
		{message: incoming{id: "om_text", text: "old input", privateAuthorized: true}},
	}}
	q := &inbox{pending: 2}
	turn := queuedTurnContext{Context: ctx, inbox: q, lane: l, scope: scope}
	loading := make(chan struct{})
	var notices int
	checkpoint := turn.withTurnInput(ctx, scope, turnInputOptions{
		loadImages: func(ctx context.Context, _ incoming) ([]string, error) {
			close(loading)
			<-ctx.Done()
			return nil, ctx.Err()
		},
		reportImageFailure: func(incoming) { notices++ },
	})
	result := make(chan error, 1)
	go func() {
		batch, err := conversationtest.TakeFollowUpTexts(checkpoint)
		assert.Empty(t, batch)
		result <- err
	}()
	receive(t, loading)
	require.True(t, q.mu.TryLock(), "image download must not hold the admission lock")
	empty := len(l.waiting) == 0
	q.mu.Unlock()
	assert.True(t, empty, "the old batch must already be detached")
	cancel()
	require.ErrorIs(t, receive(t, result), context.Canceled)
	assert.Zero(t, notices, "reset should not generate a missing-image notice for the old turn")
}

func followUpFixtureProvider(t *testing.T, backend string, transport http.RoundTripper) conversation.Model {
	t.Helper()
	if backend == "openai" {
		provider, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "Fixture prompt", &http.Client{Transport: transport})
		require.NoError(t, err)
		return provider
	}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	tokens, err := json.Marshal(map[string]any{
		"access_token": "fixture-access", "refresh_token": "fixture-refresh", "account_id": "fixture-account", "expires_at": time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tokens.json"), tokens, 0600))
	session, err := codex.NewSession(dir)
	require.NoError(t, err)
	provider, err := codex.NewModel(session, "gpt-6.2-astra", "Fixture prompt", "")
	require.NoError(t, err)
	return provider
}

func followUpToolResponse(backend, name, args string, withRemoval bool) *http.Response {
	type call struct{ id, name, args string }
	calls := []call{{"fixture_first", name, args}}
	if withRemoval {
		calls = append(calls, call{"fixture_remove", "manage_ticker", `{"action":"remove","name":"reminder"}`})
	}
	wire := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		if backend == "codex" {
			wire = append(wire, map[string]any{
				"type": "function_call", "call_id": c.id, "name": c.name, "arguments": c.args, "status": "completed",
			})
		} else {
			wire = append(wire, map[string]any{
				"id": c.id, "type": "function", "function": map[string]string{"name": c.name, "arguments": c.args},
			})
		}
	}
	if backend == "codex" {
		return followUpCodexResponse(wire)
	}
	body, _ := json.Marshal(map[string]any{"choices": []map[string]any{{
		"finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "tool_calls": wire},
	}}})
	return fixtureResponse(http.StatusOK, string(body))
}

func followUpCodexResponse(output []map[string]any) *http.Response {
	body, _ := json.Marshal(map[string]any{
		"type": "response.completed", "response": map[string]any{"status": "completed", "output": output},
	})
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader("data: " + string(body) + "\n\n"))}
}

type failingFollowUpStore struct{ conversation.ContextStore }

func (failingFollowUpStore) AddUserInputs(context.Context, conversation.Key, int64, []conversation.UserInput) error {
	return errors.New("fixture write failure")
}

func TestFeishuFollowUpSaveFailureDoesNotAcknowledge(t *testing.T) {
	ctx := t.Context()
	store, channels := storetest.Open(t, t.TempDir())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	bound := bindFeishuFixture(t, channels, scope)
	key := bound.Key
	l := &lane{waiting: []laneWork{{message: incoming{id: "om_next", text: "supplement", privateAuthorized: true}}}}
	turn := queuedTurnContext{Context: ctx, inbox: &inbox{pending: 1}, lane: l, scope: scope}
	progress := new(progressHistory)
	progress.append(time.Unix(0, 0), "💭 initial progress", true)
	var reactions sync.WaitGroup
	b := bot{react: func(context.Context, string) { t.Error("reacted to unsaved input") }}
	session := conversation.New(modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		batch, err := conversationtest.TakeFollowUpTexts(ctx)
		assert.Empty(t, batch)
		return "", err
	}), failingFollowUpStore{bound.History}, key)
	_, err := session.Reply(turn.withTurnInput(ctx, scope, turnInputOptions{
		report: b.followUpReporter(ctx, progress, &reactions),
	}), "initial")
	reactions.Wait()
	require.ErrorIs(t, err, conversation.ErrHistory)
	assert.Equal(t, "08:00:00 💭 initial progress", progress.snapshot())
	assert.Empty(t, progress.sealed)
	turns := handoffFixtureTurns(t, store, feishuMapping{Key: key, Scope: scope})
	require.Len(t, turns, 1)
	assert.Equal(t, "initial", turns[0].User)
}

func TestFeishuFollowUpClaimAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	next := laneWork{message: incoming{id: "om_next", text: "first", privateAuthorized: true}}
	last := laneWork{message: incoming{id: "om_last", text: "second", privateAuthorized: true}}
	l := &lane{waiting: []laneWork{next}}
	q := &inbox{pending: 1}
	turn := queuedTurnContext{Context: ctx, inbox: q, lane: l, scope: scope}
	var claimed bool
	checkpoint := turn.withTurnInput(t.Context(), scope, turnInputOptions{claimed: func() bool { return claimed }})
	batch, err := conversationtest.TakeFollowUpTexts(checkpoint)
	require.NoError(t, err)
	assert.Empty(t, batch)
	assert.Equal(t, []laneWork{next}, l.waiting)
	assert.Equal(t, 1, q.pending)
	assert.Empty(t, l.consumed)

	claimed = true
	batch, err = conversationtest.TakeFollowUpTexts(checkpoint)
	require.NoError(t, err)
	assert.Equal(t, []string{"first"}, batch)
	assert.Equal(t, []string{"om_next"}, l.consumed)
	assert.Zero(t, q.pending)

	l.waiting = append(l.waiting, last)
	q.pending++
	cancel()
	batch, err = conversationtest.TakeFollowUpTexts(checkpoint)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, batch)
	assert.Equal(t, []laneWork{last}, l.waiting)
	assert.Equal(t, 1, q.pending)
}

func TestFeishuFollowUpAfterFinalCheckpointStartsNextTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		channels := testChannels(t)
		first, late := fixtureEvent(t), fixtureEvent(t)
		late.Event.Message.MessageId = new("om_late")
		late.Event.Message.Content = new(`{"text":"arrived after final checkpoint"}`)
		publishing, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		var posted []string
		b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
			model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				batch, err := conversationtest.TakeFollowUpTexts(ctx)
				assert.Empty(t, batch)
				return messages[len(messages)-1].Content, err
			}),
			reply: func(ctx context.Context, in incoming, content string) error {
				assert.Equal(t, richText(in.text), content)
				if in.id == "om_first" {
					close(publishing)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				posted = append(posted, in.id)
				return nil
			},
			cards: &progressCards{
				create: func(context.Context, string, string, int, string) (string, error) {
					t.Error("late message produced a follow-up card")
					return "", nil
				},
			},
		}
		q := newInbox(ctx, b.cfg, b.turn)
		defer q.close()
		defer finish()
		submit := b.receiver(q)
		require.NoError(t, submit(ctx, first))
		select {
		case <-publishing:
		case <-time.After(5 * time.Second):
			t.Fatal("first turn did not reach reply publication")
		}
		require.NoError(t, submit(ctx, late))
		finish()
		q.workers.Wait()
		assert.Equal(t, []string{"om_first", "om_late"}, posted)
	})
}

func TestFeishuFollowUpStopsAtIndependentQueueHead(t *testing.T) {
	ctx := t.Context()
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})

	work := func(text string) laneWork {
		return laneWork{message: incoming{id: text, text: text, privateAuthorized: true}}
	}
	for _, tc := range []struct {
		name    string
		barrier laneWork
	}{
		{"image", laneWork{message: incoming{image: true, privateAuthorized: true}}},
		{"command", laneWork{message: incoming{command: "new"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &lane{waiting: []laneWork{work("first"), work("second"), tc.barrier, work("later")}}
			q := &inbox{pending: len(l.waiting)}
			turn := queuedTurnContext{Context: ctx, inbox: q, lane: l, scope: scope}
			checkpoint := turn.withTurnInput(ctx, scope, turnInputOptions{})
			batch, err := conversationtest.TakeFollowUpTexts(checkpoint)
			require.NoError(t, err)
			assert.Equal(t, []string{"first", "second"}, batch)
			batch, err = conversationtest.TakeFollowUpTexts(checkpoint)
			require.NoError(t, err)
			assert.Empty(t, batch)
			assert.Equal(t, []laneWork{tc.barrier, work("later")}, l.waiting)
			assert.Equal(t, 2, q.pending)
		})
	}
}
