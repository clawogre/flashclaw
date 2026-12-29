package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/model"
	"flashclaw/internal/tools"
)

func TestFeishuWaitProviderFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name, chat                     string
		group, emptyQuote, lookupError bool
	}{
		{name: "private", chat: "oc_private"},
		{name: "allowlisted group", chat: "oc_group", group: true},
		{name: "mention-only non-file quote before follow-ups", chat: "oc_group", group: true, emptyQuote: true},
		{name: "failed quote lookup before plain follow-up", chat: "oc_group", group: true, lookupError: true},
		{name: "failed mention-only quote lookup before follow-ups", chat: "oc_group", group: true, emptyQuote: true, lookupError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, channels, _ := openTestStore(t, t.TempDir())
				const initial, followUp, otherText = "Wait for my next message", "The answer is violet", "Other chat secret"
				type message struct{ Role, Content string }
				type request struct {
					Tools    []struct{ Function tools.Definition }
					Messages []message
				}
				var waitingRequests, otherRequests []request
				resumeModel := make(chan struct{})
				var lookups int
				resumeLookup := make(chan struct{})
				client := &http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					var req request
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						return nil, err
					}
					if len(req.Messages) < 2 {
						return nil, fmt.Errorf("missing test input")
					}
					switch req.Messages[1].Content {
					case otherText:
						otherRequests = append(otherRequests, req)
					case initial:
						waitingRequests = append(waitingRequests, req)
						if len(waitingRequests) == 1 {
							return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"wait_fixture","type":"function","function":{"name":"wait_for","arguments":"{}"}}]}}]}`), nil
						}
						select {
						case <-resumeModel:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					default:
						return nil, fmt.Errorf("unexpected test input")
					}
					return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"fixture answer"}}]}`), nil
				})}
				provider, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "Feishu wait fixture", client)
				require.NoError(t, err)
				posts := make(chan incoming, 8)
				notices := make(chan incoming, 8)
				core, _ := observer.New(zap.WarnLevel)
				logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
					if entry.Message == "Feishu inbound file unavailable" {
						time.Sleep(time.Second)
					}
					return nil
				}))
				b := bot{cfg: fixtureConfig, storage: channels, logger: logger, model: provider,
					reply: func(ctx context.Context, in incoming, content string) error {
						if in.replyUUIDSuffix == "\x00file_failure" {
							assert.Equal(t, fileFailureNotice, assertSingleMarkdownPost(t, content))
							tracker := debugTracker(ctx)
							if assert.NotNil(t, tracker) {
								assert.Equal(t, busyturn.Model, tracker.Read().Phase)
							}
							notices <- in
							return nil
						}
						assert.Empty(t, in.replyUUIDSuffix)
						assert.JSONEq(t, richText("fixture answer"), content)
						posts <- in
						return nil
					},
				}
				if tc.group {
					api := lark.NewClient("cli_waitfixture", "fake-value",
						lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
						lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
							if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
								return fixtureResponse(http.StatusOK, syntheticImageToken), nil
							}
							assert.Equal(t, http.MethodGet, req.Method)
							if !assert.Equal(t, "/open-apis/im/v1/messages/om_parent", req.URL.Path) {
								return nil, fmt.Errorf("unexpected Feishu request %s", req.URL.Path)
							}
							lookups++
							select {
							case <-resumeLookup:
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
							if tc.lookupError {
								return fixtureResponse(http.StatusForbidden, `{"code":230001,"msg":"fixture denied"}`), nil
							}
							return fixtureResponse(http.StatusOK, `{"code":0,"data":{"items":[{"message_id":"om_parent","chat_id":"oc_group","msg_type":"text"}]}}`), nil
						})))
					b.files = &fileIngress{api: api, slots: make(chan struct{}, 1)}
				}
				q := newInbox(t.Context(), b.cfg, b.turn)
				defer q.close()
				event := func(chat, id, body string, group bool) *larkim.P2MessageReceiveV1 {
					evt := fixtureEvent(t)
					msg := evt.Event.Message
					if group {
						fixtureGroup(msg)
						body = "@_user_1 " + body
					}
					content, err := json.Marshal(map[string]string{"text": body})
					require.NoError(t, err)
					msg.ChatId, msg.MessageId, msg.Content = new(chat), new(id), new(string(content))
					return evt
				}
				submit := func(evt *larkim.P2MessageReceiveV1) {
					require.NoError(t, b.receiver(q)(t.Context(), evt))
				}

				first := event(tc.chat, "om_initial", initial, tc.group)
				submit(first)
				synctest.Wait()
				require.Len(t, waitingRequests, 1)
				require.Len(t, waitingRequests[0].Tools, 4)
				assert.Equal(t, "query_command", waitingRequests[0].Tools[0].Function.Name)
				assert.Equal(t, "do_nothing", waitingRequests[0].Tools[1].Function.Name)
				assert.Equal(t, "manage_ticker", waitingRequests[0].Tools[3].Function.Name)
				def := waitingRequests[0].Tools[2].Function
				assert.Equal(t, "wait_for", def.Name)
				assert.Contains(t, def.Description, "1 to 3600 seconds (default 60)")
				assert.JSONEq(t, `{"type":"object","additionalProperties":false,"properties":{"seconds":{"type":"integer","minimum":1,"maximum":3600,"default":60}}}`, string(def.Parameters))
				assert.Contains(t, def.Description, "follow_up, command or timeout")
				assert.Contains(t, def.Description, "without being consumed")
				assert.NotContains(t, def.Description, "ticker")

				submit(first)
				foreign := event(tc.chat, "om_foreign", "Denied sender", tc.group)
				foreign.Event.Sender.SenderId.OpenId = new("ou_other")
				submit(foreign)
				if tc.group {
					unaddressed := event(tc.chat, "om_unaddressed", "Missing mention", true)
					unaddressed.Event.Message.Mentions = nil
					submit(unaddressed)
				}
				// Reuse the ID across scopes so the later same-chat text must
				// still be admitted even after the other chat finishes.
				submit(event("oc_other", "om_next", otherText, false))
				synctest.Wait()
				require.Len(t, waitingRequests, 1)
				require.Len(t, otherRequests, 1)
				assert.Equal(t, []message{{Role: "user", Content: otherText}}, otherRequests[0].Messages[1:])
				require.Len(t, posts, 1)
				assert.Equal(t, "oc_other", (<-posts).chat)

				next := event(tc.chat, "om_next", followUp, tc.group)
				const second = "Second plain follow-up"
				quoted := next
				if tc.emptyQuote {
					quoted = event(tc.chat, "om_empty", "", true)
				}
				if tc.group {
					quoted.Event.Message.ParentId = new("om_parent")
				}
				submit(quoted)
				if tc.group {
					synctest.Wait()
					require.Equal(t, 1, lookups)
					if tc.emptyQuote {
						submit(next)
					}
					submit(event(tc.chat, "om_second", second, true))
					submit(next)
					synctest.Wait()
					require.Len(t, waitingRequests, 1)
					require.Empty(t, posts)
					close(resumeLookup)
				}
				synctest.Wait()
				require.Len(t, waitingRequests, 2)
				require.Empty(t, posts)
				if tc.lookupError {
					time.Sleep(time.Second)
					synctest.Wait()
					require.Len(t, notices, 1)
				}
				submit(next)
				close(resumeModel)
				q.workers.Wait()
				submit(next)
				if tc.emptyQuote {
					submit(quoted)
				}
				q.workers.Wait()
				require.Len(t, waitingRequests, 2)
				assert.Contains(t, waitingRequests[1].Messages, message{Role: "tool", Content: `{"reason":"follow_up"}`})
				msgs := waitingRequests[1].Messages
				require.NotEmpty(t, msgs)
				wantFollowUps := []message{{Role: "user", Content: followUp}}
				if tc.group {
					wantFollowUps = append(wantFollowUps, message{Role: "user", Content: second})
					assert.Equal(t, 1, lookups)
				}
				require.GreaterOrEqual(t, len(msgs), len(wantFollowUps))
				assert.Equal(t, wantFollowUps, msgs[len(msgs)-len(wantFollowUps):])
				for _, msg := range msgs {
					assert.NotContains(t, msg.Content, otherText)
					assert.NotContains(t, msg.Content, "Denied sender")
					assert.NotContains(t, msg.Content, "Missing mention")
				}
				if tc.lookupError {
					require.Len(t, notices, 1)
					assert.Equal(t, *quoted.Event.Message.MessageId, (<-notices).id)
				} else {
					assert.Empty(t, notices)
				}
				require.Len(t, posts, 1)
				post := <-posts
				assert.Equal(t, tc.chat, post.chat)
				assert.Equal(t, "om_initial", post.id)

				ctx := t.Context()
				bound := bindFeishuFixture(t, channels, scopeFor(b.cfg, post))
				key := bound.Key
				state, err := bound.History.LoadContext(ctx, key)
				require.NoError(t, err)
				turns, err := bound.History.OldestTurns(ctx, key, 0, state.LastID, 10)
				require.NoError(t, err)
				require.Len(t, turns, 1)
				wantUser := initial + "\n\n" + followUp
				if tc.group {
					wantUser += "\n\n" + second
				}
				if tc.group && !tc.emptyQuote {
					scope := resolveFixtureScope(t, store, scopeFor(b.cfg, post))
					history, err := store.History(ctx, scope, 0, state.LastID, 10)
					require.NoError(t, err)
					require.Len(t, history, 1)
					var metadata []string
					for _, step := range history[0].Steps {
						if step.Kind == "input" && step.Body == followUp {
							metadata = append(metadata, string(step.Metadata))
						}
					}
					require.Len(t, metadata, 1)
					assert.JSONEq(t, `{"native_reply_id":"om_parent","authored":{"message_id":"om_next","text":"The answer is violet"}}`, metadata[0])
				}
				assert.Equal(t, wantUser, turns[0].User)
				assert.Equal(t, "fixture answer", turns[0].Assistant)
				require.Len(t, turns[0].ToolRounds, 1)
				require.Len(t, turns[0].ToolRounds[0].Calls, 1)
				assert.JSONEq(t, `{"reason":"follow_up"}`, turns[0].ToolRounds[0].Calls[0].HistoryResult())
			})
		})
	}
}

func TestFeishuWaitQueue(t *testing.T) {
	for _, tc := range []struct {
		name, args, result           string
		items                        []incoming
		consume                      int
		elapsed, wakeAfter           time.Duration
		cancel, question, quotedFile bool
	}{
		{name: "default timeout", args: `{}`, result: `{"reason":"timeout"}`, elapsed: time.Minute},
		{name: "long timeout", args: `{"seconds":300}`, result: `{"reason":"timeout"}`, elapsed: 5 * time.Minute},
		{name: "parent deadline", args: `{"seconds":3600}`, result: `{"error":"tool call canceled"}`, elapsed: 10 * time.Minute},
		{name: "ordinary text bypasses active question", args: `{}`, result: `{"reason":"queued_turn"}`, question: true,
			items: []incoming{{text: "queued"}}},
		{name: "long wait follow-up", args: `{"seconds":3600}`, result: `{"reason":"follow_up"}`,
			items: []incoming{{text: "queued"}}, elapsed: 2 * time.Minute, wakeAfter: 2 * time.Minute},
		{name: "invalid", args: `{"seconds":3601}`, result: `{"error":"seconds must be an integer from 1 to 3600"}`, items: []incoming{{text: "queued"}}},
		{name: "canceled", args: `{}`, result: `{"error":"tool call canceled"}`, items: []incoming{{image: true}, {text: "queued"}}, cancel: true},
		{name: "resolved file quote at head", args: `{"seconds":1}`, result: `{"reason":"timeout"}`, quotedFile: true,
			items: []incoming{{fileParent: "om_parent", text: "file caption"}, {text: "queued"}, {fileParent: "om_later", text: "later quote"}}, elapsed: time.Second},
		{name: "attachment at head", args: `{"seconds":1}`, result: `{"reason":"timeout"}`, items: []incoming{{image: true}, {text: "queued"}}, elapsed: time.Second},
		{name: "no per-turn cap", args: `{"seconds":1}`, result: `{"reason":"timeout"}`, consume: 9, elapsed: time.Second,
			items: []incoming{{text: "1"}, {text: "2"}, {text: "3"}, {text: "4"}, {text: "5"}, {text: "6"}, {text: "7"}, {text: "8"}, {text: "9"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := incoming{chat: "oc_private", id: "om_initial", text: "start", privateAuthorized: true}
				scope := scopeFor(fixtureConfig, first)
				start := make(chan struct{})
				cancelWait := make(chan context.CancelFunc, 1)
				firstBatch := make(chan struct{})
				remaining := make(chan struct{})
				var handled []incoming
				var lookups int
				fileBody := `{"file_key":"fixture","file_name":"example.txt"}`
				parent := t.Context()
				if tc.name == "parent deadline" {
					deadlineCtx, cancel := context.WithTimeout(parent, tc.elapsed)
					defer cancel()
					parent = deadlineCtx
				}
				q := newInbox(parent, fixtureConfig, func(ctx context.Context, in incoming) {
					handled = append(handled, in)
					if in != first {
						return
					}
					<-start
					queued := ctx.(queuedTurnContext)
					wrongApp, wrongUser, wrongKind, wrongChat := scope, scope, scope, scope
					wrongApp.AppID, wrongUser.UserOpenID = "cli_other", "ou_other"
					wrongKind.ChatKind, wrongChat.ChatID = "group", "oc_other"
					assert.Nil(t, tools.ForTurn(queued.withTurnInput(ctx, wrongApp, turnInputOptions{}), nil))
					assert.Nil(t, tools.ForTurn(queued.withTurnInput(ctx, wrongUser, turnInputOptions{}), nil))
					assert.Nil(t, tools.ForTurn(queued.withTurnInput(ctx, wrongKind, turnInputOptions{}), nil))
					assert.Nil(t, tools.ForTurn(queued.withTurnInput(ctx, wrongChat, turnInputOptions{}), nil))
					ctx = queued.withTurnInput(ctx, scope, turnInputOptions{
						inspectFile: func(_ context.Context, in incoming) incoming {
							lookups++
							assert.Equal(t, "om_parent", in.fileParent)
							in.fileBody = &fileBody
							return in
						},
					})
					turn := tools.ForTurn(ctx, nil)
					if tc.consume > 0 {
						before := time.Now()
						got := turn.Execute(ctx, "wait_for", tc.args)
						assert.JSONEq(t, `{"reason":"follow_up"}`, got.Output)
						assert.Equal(t, before, time.Now())
						batch, err := conversationtest.TakeFollowUpTexts(ctx)
						assert.NoError(t, err)
						assert.Equal(t, []string{"1"}, batch)
						close(firstBatch)
						select {
						case <-remaining:
						case <-ctx.Done():
							return
						}
						nextBatch, err := conversationtest.TakeFollowUpTexts(ctx)
						assert.NoError(t, err)
						assert.Equal(t, []string{"2", "3", "4", "5", "6", "7", "8", "9"}, nextBatch)
					}
					callCtx, cancel := context.WithCancel(ctx)
					defer cancel()
					if tc.cancel {
						cancelWait <- cancel
					}
					before := time.Now()
					got := turn.Execute(callCtx, "wait_for", tc.args)
					assert.Contains(t, got.Output, tc.result)
					assert.Equal(t, tc.elapsed, time.Since(before))
					batch, err := conversationtest.TakeFollowUpTexts(ctx)
					if tc.name == "parent deadline" {
						assert.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
						assert.ErrorIs(t, err, context.DeadlineExceeded)
						return
					}
					assert.NoError(t, err)
					if tc.name == "invalid" || tc.wakeAfter > 0 {
						assert.Equal(t, []string{"queued"}, batch)
					} else {
						assert.Empty(t, batch)
					}
				})
				defer q.close()
				if tc.question {
					q.questions = newQuestions(fixtureConfig, nil, nil, zap.NewNop())
					q.questions.active[first.chat] = &question{scope: scope, message: "om_question"}
				}
				require.NoError(t, q.submit(t.Context(), first))
				var queued []incoming
				for i, item := range tc.items {
					item.chat, item.id, item.privateAuthorized = first.chat, fmt.Sprintf("om_item%d", i), true
					if tc.wakeAfter == 0 && (tc.consume == 0 || i == 0) {
						require.NoError(t, q.submit(t.Context(), item))
					}
					queued = append(queued, item)
				}
				close(start)
				if tc.wakeAfter > 0 {
					synctest.Wait()
					time.Sleep(tc.wakeAfter)
					require.NoError(t, q.submit(t.Context(), queued[0]))
				}
				if tc.consume > 0 {
					<-firstBatch
					for _, item := range queued[1:] {
						require.NoError(t, q.submit(t.Context(), item))
					}
					close(remaining)
				}
				if tc.cancel {
					cancel := <-cancelWait
					synctest.Wait()
					cancel()
				}
				q.workers.Wait()
				consumed := tc.consume
				if tc.name == "invalid" || tc.wakeAfter > 0 {
					consumed = 1
				}
				if tc.quotedFile {
					assert.Equal(t, 1, lookups)
					queued[0].fileBody = &fileBody
				} else {
					assert.Zero(t, lookups)
				}
				assert.Equal(t, append([]incoming{first}, queued[consumed:]...), handled)
				assert.Zero(t, q.pending)
				assert.Empty(t, q.lanes)
			})
		})
	}
}

func TestFeishuWaitQuestionCallbacks(t *testing.T) {
	for _, tc := range []struct {
		name, action, want             string
		mode                           tools.QuestionMode
		selected                       uint8
		submit, sendText, quote, group bool
	}{
		{name: "multi toggle on", mode: tools.QuestionMulti, action: "2", want: "✓ Beta"},
		{name: "multi toggle off", mode: tools.QuestionMulti, action: "2", selected: 2, want: "Beta"},
		{name: "toggle then ordinary text", mode: tools.QuestionMulti, action: "2", want: "✓ Beta", sendText: true},
		{name: "toggle then quoted text", mode: tools.QuestionMulti, action: "2", want: "✓ Beta", sendText: true, quote: true},
		{name: "toggle then group question quote", mode: tools.QuestionMulti, action: "2", want: "✓ Beta", sendText: true, quote: true, group: true},
		{name: "single submits", mode: tools.QuestionSingle, action: "2", want: "✅ Beta", submit: true},
		{name: "multi submits", mode: tools.QuestionMulti, action: "submit", selected: 2, want: "✅ Beta", submit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				first := incoming{chat: "oc_private", id: "om_wait", text: "start", privateAuthorized: true}
				if tc.group {
					first = incoming{chat: "oc_group", id: "om_wait", text: "start", group: true}
				}
				scope := scopeFor(fixtureConfig, first)
				card := &question{id: "ask_test", message: "om_card", scope: scope, selected: tc.selected,
					spec: tools.TelegramQuestion{Text: "Choose", Mode: tc.mode,
						Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}}
				edits := make(chan string, 2)
				qs := newQuestions(fixtureConfig, nil, func(_ context.Context, id, content string) error {
					assert.Equal(t, card.message, id)
					edits <- content
					return nil
				}, zap.NewNop())
				qs.active[scope.ChatID] = card
				waited := make(chan string, 1)
				answers := make(chan incoming, 1)
				q := newInbox(ctx, fixtureConfig, func(_ context.Context, in incoming) {
					answers <- in
				})
				defer q.close()
				q.questions = qs
				wake := inboxTimer(first, -1)
				q.handleTimer = func(ctx context.Context, _ tickerWake) {
					turn := ctx.(queuedTurnContext)
					ctx = turn.withTurnInput(ctx, scope, turnInputOptions{
						claimed: func() bool { return true },
						inspectFile: func(_ context.Context, in incoming) incoming {
							in.fileParent = ""
							return in
						},
					})
					got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":5}`)
					batch, err := conversationtest.TakeFollowUpTexts(ctx)
					assert.NoError(t, err)
					assert.Empty(t, batch)
					waited <- got.Output
				}
				displayed := testQuestionCard{chat: first.chat, id: card.message, content: questionContent(card, 0, tc.selected, false)}
				choices := questionChoices(t, displayed.content)
				require.True(t, q.tryAdmitTimer(ctx, wake))
				synctest.Wait()
				require.True(t, qs.accept(ctx, q, actionEvent(displayed, choices[tc.action])))
				synctest.Wait()
				if tc.submit {
					require.Len(t, waited, 1)
					assert.JSONEq(t, `{"reason":"queued_turn"}`, <-waited)
					q.workers.Wait()
					require.Len(t, answers, 1)
					assert.Equal(t, "通过 Feishu 按钮选择了第 2 项。", (<-answers).text)
				}
				require.Len(t, edits, 1, "the selected state is reflected before later input")
				updated := <-edits
				assert.Contains(t, updated, tc.want)
				if tc.name == "multi toggle off" {
					assert.NotContains(t, updated, "✓ Beta")
				}
				if !tc.submit {
					require.Empty(t, waited, "changing a selection must not end the wait early")
					assert.Empty(t, answers, "changing a selection must not start a turn")
					if !tc.sendText {
						time.Sleep(5 * time.Second)
						q.workers.Wait()
						require.Len(t, waited, 1)
						assert.JSONEq(t, `{"reason":"timeout"}`, <-waited)
						assert.Empty(t, answers)
					} else {
						const answer = "Later message"
						var parent string
						if tc.quote {
							parent = card.message
						}
						in, ok := accept(fixtureConfig, questionTextEvent(t, tc.group, first.chat, "om_answer", parent, answer))
						require.True(t, ok)
						if tc.group {
							assert.True(t, in.unresolvedFileQuote())
							empty, accepted := accept(fixtureConfig, questionTextEvent(t, true, first.chat, "om_empty", parent, ""))
							require.True(t, accepted)
							require.NoError(t, q.submit(ctx, empty))
							synctest.Wait()
							assert.Empty(t, waited, "a mention without an answer must not wake the wait")
						}
						require.NoError(t, q.submit(ctx, in))
						synctest.Wait()
						require.Len(t, waited, 1, "later text must resume the wait without a timeout")
						assert.JSONEq(t, `{"reason":"queued_turn"}`, <-waited)
						q.workers.Wait()
						require.Len(t, answers, 1)
						got := <-answers
						assert.Equal(t, answer, got.text)
						assert.Empty(t, got.questionContext)
						assert.Equal(t, parent, got.nativeReplyID)
						require.NoError(t, q.submit(ctx, in))
						q.workers.Wait()
						assert.Empty(t, answers)
					}
				}
				assert.Zero(t, q.pending)
				assert.Empty(t, q.lanes)
			})
		})
	}
}

func TestFeishuWaitAcceptsToggleAcrossWaitDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		first := incoming{chat: "oc_private", privateAuthorized: true}
		wake := inboxTimer(first, -1)
		scope := wake.mapping.Scope
		card := &question{id: "ask_test", message: "om_card", scope: scope,
			spec: tools.TelegramQuestion{Text: "Choose", Mode: tools.QuestionMulti,
				Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}}
		patchStarted, releasePatch := make(chan struct{}), make(chan struct{})
		var events []string
		qs := newQuestions(fixtureConfig, nil, func(ctx context.Context, id, content string) error {
			assert.Equal(t, card.message, id)
			if !strings.Contains(content, "✓ Beta") {
				return nil
			}
			close(patchStarted)
			select {
			case <-releasePatch:
				events = append(events, "patched")
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, zap.NewNop())
		qs.active[scope.ChatID] = card
		q := newInbox(ctx, fixtureConfig, func(_ context.Context, in incoming) {
			events = append(events, in.text)
		})
		defer q.close()
		q.questions = qs
		q.handleTimer = func(ctx context.Context, _ tickerWake) {
			turn := ctx.(queuedTurnContext)
			ctx = turn.withTurnInput(ctx, scope, turnInputOptions{})
			got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":1}`)
			assert.JSONEq(t, `{"reason":"timeout"}`, got.Output)
			events = append(events, "timeout")
		}
		displayed := testQuestionCard{chat: first.chat, id: card.message, content: questionContent(card, 0, 0, false)}
		require.True(t, q.tryAdmitTimer(ctx, wake))
		synctest.Wait()
		require.True(t, qs.accept(ctx, q, actionEvent(displayed, questionChoices(t, displayed.content)["2"])))
		<-patchStarted
		for _, text := range []string{"one", "two"} {
			in, ok := accept(fixtureConfig, questionTextEvent(t, false, first.chat, "om_"+text, "", text))
			require.True(t, ok)
			require.NoError(t, q.submit(ctx, in))
		}
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Empty(t, events, "later messages cannot overtake the admitted click")
		close(releasePatch)
		q.workers.Wait()
		assert.Equal(t, []string{"patched", "timeout", "one", "two"}, events)
		assert.EqualValues(t, 2, card.selected)
	})
}

func TestFeishuSlowQuoteDoesNotBlockTurn(t *testing.T) {
	for _, tc := range []struct {
		name, args, output string
		command            bool
		elapsed            time.Duration
	}{
		{name: "command", args: `{"seconds":5}`, output: `{"reason":"command"}`, command: true},
		{name: "timeout", args: `{"seconds":1}`, output: `{"reason":"timeout"}`, elapsed: time.Second},
		{name: "no wait tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := incoming{chat: "oc_group", id: "om_initial", text: "start", group: true}
				quote := incoming{chat: first.chat, id: "om_quote", fileParent: "om_parent", group: true}
				command := incoming{chat: first.chat, id: "om_command", command: chatcommands.Compact, group: true}
				start, checkpoint := make(chan struct{}), make(chan struct{})
				lookupStarted := make(chan struct{}, 2)
				lookupCanceled := make(chan error, 2)
				var handled []incoming
				q := newInbox(t.Context(), fixtureConfig, func(ctx context.Context, in incoming) {
					handled = append(handled, in)
					if in != first {
						return
					}
					queued := ctx.(queuedTurnContext)
					ctx = queued.withTurnInput(ctx, queued.scope, turnInputOptions{
						inspectFile: func(ctx context.Context, in incoming) incoming {
							lookupStarted <- struct{}{}
							<-ctx.Done()
							lookupCanceled <- ctx.Err()
							// A canceled result must not modify the queued quote.
							in.fileParent = ""
							return in
						},
					})
					<-start
					before := time.Now()
					if tc.args != "" {
						got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", tc.args)
						assert.JSONEq(t, tc.output, got.Output)
					}
					for range 2 {
						batch, err := conversationtest.TakeFollowUpTexts(ctx)
						assert.NoError(t, err)
						assert.Empty(t, batch)
					}
					assert.Equal(t, tc.elapsed, time.Since(before))
					close(checkpoint)
				})
				defer q.close()
				require.NoError(t, q.submit(t.Context(), first))
				require.NoError(t, q.submit(t.Context(), quote))
				close(start)
				if tc.command {
					synctest.Wait()
					require.Len(t, lookupStarted, 1)
					require.NoError(t, q.submit(t.Context(), command))
				}
				select {
				case <-checkpoint:
				case <-time.After(2 * time.Second):
					t.Error("model checkpoint waited for the unresolved quote")
					q.cancel()
				}
				q.workers.Wait()
				synctest.Wait()
				want := []incoming{first, quote}
				if tc.command {
					want = append(want, command)
				}
				assert.Equal(t, want, handled)
				assert.Len(t, lookupStarted, 1)
				require.Len(t, lookupCanceled, 1)
				assert.ErrorIs(t, <-lookupCanceled, context.Canceled)
				assert.Zero(t, q.pending)
			})
		})
	}
}

func TestFeishuWaitFileReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, chat                        string
		group, post, newFile, unavailable bool
	}{
		{name: "group quote redelivery", chat: "oc_group", group: true},
		{name: "private file redelivery", chat: "oc_private"},
		{name: "new private file stays ahead of text", chat: "oc_private", newFile: true},
		{name: "private post redelivery", chat: "oc_private", post: true},
		{name: "group post redelivery", chat: "oc_group", group: true, post: true},
		{name: "new private post stays ahead of text", chat: "oc_private", post: true, newFile: true},
		{name: "new group post stays ahead of text", chat: "oc_group", group: true, post: true, newFile: true},
		{name: "group post with unavailable receipt is rechecked in its turn", chat: "oc_group", group: true, post: true, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				_, channels, _ := openTestStore(t, t.TempDir())
				first := incoming{chat: tc.chat, id: "om_initial", text: "start", group: tc.group, privateAuthorized: !tc.group}
				file := incoming{chat: first.chat, id: "om_received", group: tc.group, privateAuthorized: !tc.group}
				if tc.post {
					evt := fixtureEvent(t)
					msg := evt.Event.Message
					if tc.group {
						fixtureGroup(msg)
					}
					msg.MessageId, msg.MessageType = new(file.id), new("post")
					msg.Content = new(`{"title":"post caption","content":[[` + postAt + `,
						{"tag":"media","file_key":"file_fixture","file_name":"report.pdf"}]]}`)
					var ok bool
					file, ok = accept(fixtureConfig, evt)
					require.True(t, ok)
					require.True(t, file.hasPostFiles())
					require.Equal(t, "post caption", file.text)
				} else if tc.group {
					file.text, file.fileParent = "old caption", "om_file"
				} else {
					file.fileBody = new(`{"file_key":"file_fixture","file_name":"report.pdf"}`)
				}
				followUp := incoming{chat: first.chat, id: "om_next", text: "new follow-up", group: tc.group, privateAuthorized: !tc.group}
				scope := scopeFor(fixtureConfig, first)
				bound := bindFeishuFixture(t, channels, scope)
				root, err := bound.FeishuDataRoot(ctx)
				require.NoError(t, err)
				const dir = "media/inbound/261207_203000"
				const ref = dir + "/report.pdf"
				require.NoError(t, root.MkdirAll(dir, 0o700))
				require.NoError(t, root.WriteFile(ref, []byte("fixture"), 0o600))
				id, err := bound.BeginFeishuFileTurn(ctx, bound.Key, conversation.UserInput{Text: "previously received file"}, "", file.id, ref)
				require.NoError(t, err)
				require.NoError(t, bound.History.FinishTurn(ctx, bound.Key, id, "received"))
				if tc.newFile {
					file.id = "om_newfile"
				}

				api := lark.NewClient("cli_waitfixture", "fake-value",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						t.Errorf("queue receipt check made a Feishu API request: %s", req.URL.Path)
						return nil, fmt.Errorf("unexpected Feishu API request")
					})))
				b := bot{cfg: fixtureConfig, scoped: bound, storage: channels, logger: zap.NewNop(),
					files: &fileIngress{api: api, slots: make(chan struct{}, 1)},
					reply: func(_ context.Context, _ incoming, content string) error {
						t.Errorf("unexpected standalone reply: %s", content)
						return nil
					},
					model: modelFunc(func(_ context.Context, _ []conversation.Message) (string, error) {
						t.Error("unexpected standalone model turn for a replayed post")
						return "", nil
					}),
				}
				staysQueued := tc.newFile || tc.unavailable
				result := make(chan string, 1)
				var handled []incoming
				q := newInbox(ctx, b.cfg, func(ctx context.Context, in incoming) {
					handled = append(handled, in)
					if in != first {
						if tc.unavailable && in.id == file.id {
							b.turn(ctx, in)
						}
						return
					}
					turn := ctx.(queuedTurnContext)
					ctx = turn.withTurnInput(ctx, scope, turnInputOptions{
						inspectFile: func(ctx context.Context, in incoming) incoming {
							if tc.unavailable {
								canceled, cancel := context.WithCancel(ctx)
								cancel()
								ctx = canceled
							}
							return b.inspectFileCandidate(ctx, in, bound.Key, scope)
						},
						reportFileFailure: func(in incoming) { t.Errorf("unexpected file failure notice for %s", in.id) },
					})
					got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":5}`)
					batch, err := conversationtest.TakeFollowUpTexts(ctx)
					assert.NoError(t, err)
					if staysQueued {
						assert.Empty(t, batch)
					} else {
						assert.Equal(t, []string{followUp.text}, batch)
					}
					result <- got.Output
				})
				defer q.close()
				require.NoError(t, q.submit(ctx, first))
				synctest.Wait()
				require.NoError(t, q.submit(ctx, file))
				require.NoError(t, q.submit(ctx, followUp))
				synctest.Wait()
				if staysQueued {
					assert.Empty(t, result, "text cannot overtake a file without a confirmed receipt")
					q.workers.Wait()
					require.Len(t, result, 1)
					assert.JSONEq(t, `{"reason":"timeout"}`, <-result)
					file.receiptChecked = true
					assert.Equal(t, []incoming{first, file, followUp}, handled)
				} else {
					require.Len(t, result, 1, "later text should wake this wait without advancing the clock")
					assert.JSONEq(t, `{"reason":"follow_up"}`, <-result)
					// A further redelivery is suppressed by the inbox's completed set.
					require.NoError(t, q.submit(ctx, file))
					q.workers.Wait()
					assert.Equal(t, []incoming{first}, handled)
				}
				assert.Zero(t, q.pending)
			})
		})
	}
}
