package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/turnprogress"
)

func TestFeishuErrorPostBoundaryUsesSerializedRequest(t *testing.T) {
	const chat, key = "oc_fixture", "om_fixture\x00turn_error"
	const original = " 错误🧪 <at user_id=\"all\"> &\r\n\\n \t "
	plan := func(source string, fits func(string) bool) turnprogress.TurnErrorNotice {
		return turnprogress.PlanTurnError("解释", source, "time", "fixture", "reason", "version", fits)
	}
	always := func(string) bool { return true }
	inline := plan(original, always)
	body, err := json.Marshal(createMessageBody(chat, key, "post", plainPost(inline.Text)))
	require.NoError(t, err)
	source := strings.Repeat("x", turnErrorPostBytes-len(body)) + original
	fits := func(text string) bool { return turnErrorPostFits(chat, key, text) }
	boundary := plan(source, fits)
	require.Empty(t, boundary.Attachment)
	body, err = json.Marshal(createMessageBody(chat, key, "post", plainPost(boundary.Text)))
	require.NoError(t, err)
	require.Len(t, body, turnErrorPostBytes)
	require.Equal(t, source+"x", plan(source+"x", fits).Attachment)
}

func TestFeishuProviderOriginalThroughOrdinaryAndTimerTurns(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		timer, long, group           bool
		unconfirmed, revokeAfterFile bool
		interrupted                  bool
	}{
		{name: "private ordinary inline"},
		{name: "group ordinary original file", long: true, group: true},
		{name: "group timer inline", timer: true, group: true},
		{name: "private timer original file", timer: true, long: true},
		{name: "group HTTP response interrupted", group: true, long: true, interrupted: true},
		{name: "file receipt is for another chat", timer: true, long: true, group: true, unconfirmed: true},
		{name: "group revoked during upload", timer: true, long: true, group: true, revokeAfterFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := fixtureConfig
			cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
			event := fixtureEvent(t)
			if tc.group {
				fixtureGroup(event.Event.Message)
			}
			in, ok := accept(cfg, event)
			require.True(t, ok)
			scope := scopeFor(cfg, in)
			store, channels := storetest.Open(t, t.TempDir())
			original := "  上游: 🧪\r\n第二行 `<at user_id=\"all\"> & ![img](img_fixture)` Authorization: Bearer synthetic\n"
			if tc.long {
				original += strings.Repeat("🧪", 290_000)
			}
			original += "  \t\n "
			provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "fixture-only", "Fixture",
				&http.Client{Transport: traceTransport(func(_ *http.Request) (*http.Response, error) {
					resp := fixtureResponse(http.StatusBadGateway, original)
					resp.ContentLength = int64(len(original))
					if tc.interrupted {
						resp.ContentLength++
					}
					return resp, nil
				})})
			require.NoError(t, err)
			fixture := &artifactFixture{uploadBytes: new(bytes.Buffer), answer: func(kind, content string) (int, string, error) {
				if tc.unconfirmed && kind == "file" {
					return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"message_id":"om_wrong","chat_id":"oc_other","msg_type":"file","body":{"content":%q}}}`, content), nil
				}
				if tc.revokeAfterFile && kind == "upload_file" {
					for n, chat := range cfg.GroupChatIDs {
						if chat == scope.ChatID {
							cfg.GroupChatIDs[n] = "oc_revoked"
						}
					}
				}
				return 0, "", nil
			}}
			api := fixture.client(t, scope.ChatID)
			core, logs := observer.New(zap.DebugLevel)
			b := bot{cfg: cfg, storage: channels, model: provider, artifactAPI: api, logger: zap.New(core),
				telemetry: Telemetry{BuildVersion: "fixture-version"},
				notice: func(ctx context.Context, in incoming, content string) error {
					return sendNoticePost(ctx, api, in, content)
				},
				timerPost: func(ctx context.Context, chat, key, content string) error {
					return createPost(ctx, api, chat, key, content)
				},
			}
			if tc.timer {
				mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
				fireHandoffFixture(t, store, mapping)
				b.timerTurn(ctx, tickerWake{mapping: mapping})
			} else {
				b.turn(ctx, in)
			}
			want := []string{"post"}
			if tc.long && !tc.interrupted {
				want = []string{"upload_file", "file", "post"}
				require.Equal(t, []string{turnprogress.TurnErrorFilename}, fixture.fileNames)
				require.Equal(t, []byte(original), fixture.uploadBytes.Bytes())
			}
			if tc.revokeAfterFile {
				require.Equal(t, []string{"upload_file"}, fixture.kinds())
				return
			}
			require.Equal(t, want, fixture.kinds())
			nodes, err := decodePostNodes(fixture.calls[len(fixture.calls)-1].content)
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			require.Equal(t, "text", nodes[0].Tag)
			notice := nodes[0].Text
			require.Contains(t, notice, "FlashClaw：fixture-version")
			require.NotContains(t, notice, "model HTTP status 502")
			switch {
			case tc.interrupted:
				require.Contains(t, notice, "未能取得完整原始错误（读取中断）")
				require.NotContains(t, notice, "Authorization: Bearer synthetic")
			case tc.long:
				require.NotContains(t, notice, "Authorization: Bearer synthetic")
				if tc.unconfirmed {
					require.Contains(t, notice, "未能确认原始错误附件已送达")
					require.NotContains(t, notice, "原始错误见附件")
				} else {
					require.Contains(t, notice, "原始错误见附件："+turnprogress.TurnErrorFilename)
				}
			default:
				require.Contains(t, notice, "原始错误：\n"+original+"\n\n发生时间：")
			}
			for _, entry := range logs.All() {
				require.NotContains(t, fmt.Sprint(entry.ContextMap()), "Authorization: Bearer synthetic")
			}
		})
	}
}
