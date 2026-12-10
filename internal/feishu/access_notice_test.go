package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

func noticeEvent(t *testing.T) *larkim.P2MessageReceiveV1 {
	t.Helper()
	e := fixtureEvent(t)
	fixtureGroup(e.Event.Message)
	e.Event.Message.ChatId = new("oc_unlisted")
	e.Event.Message.Content = new(`{"text":"@_user_1 synthetic user content"}`)
	return e
}

func TestAccessNoticeIsolatedFromAuthorizedTurns(t *testing.T) {
	ctx := t.Context()
	requests := make(chan map[string]string, 16)
	release, unblock := context.WithCancel(ctx)
	firstReleased := make(chan struct{})
	var firstRequest atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.Equal(t, http.MethodPost, r.Method)
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_, err := fmt.Fprint(w, `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`)
			assert.NoError(t, err)
			return
		}
		assert.Equal(t, "/open-apis/im/v1/messages", r.URL.Path)
		assert.Equal(t, "receive_id_type=chat_id", r.URL.RawQuery)
		var body map[string]string
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			return
		}
		if firstRequest.CompareAndSwap(false, true) {
			requests <- body
			defer close(firstReleased)
			select {
			case <-release.Done():
			case <-r.Context().Done():
				return
			}
			_, err := fmt.Fprint(w, `{"code":123,"msg":"remote-detail om_first oc_unlisted synthetic user content ou_actor"}`)
			assert.NoError(t, err)
			return
		}
		_, err := fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_notice"}}`)
		assert.NoError(t, err)
		requests <- body
	}))
	defer server.Close()
	api := lark.NewClient("cli_noticefixture", "synthetic-secret",
		lark.WithOpenBaseUrl(server.URL), lark.WithHttpClient(server.Client()), lark.WithLogger(quietSDK{}))
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	notices := newAccessNotices(ctx, api, logger)
	defer notices.close()
	defer unblock()
	modelCalls := make(chan string, 16)
	replies := make(chan string, 16)
	reactions := make(chan string, 16)
	store, channels := storetest.Open(t, t.TempDir())
	b := bot{cfg: fixtureConfig, storage: channels, logger: logger, notices: notices,
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			modelCalls <- messages[len(messages)-1].Content
			return "synthetic response", nil
		}),
		reply: func(_ context.Context, in incoming, _ string) error {
			replies <- in.chat
			return nil
		},
		react: func(_ context.Context, id string) { reactions <- id },
	}
	q := newInbox(ctx, b.cfg, b.turn)
	defer q.close()
	handle := b.receiver(q)

	denied := noticeEvent(t)
	denied.Event.Message.Content = new(`{"text":"@_user_1 @_user_2 synthetic user content"}`)
	denied.Event.Message.Mentions = append(denied.Event.Message.Mentions, &larkim.MentionEvent{
		Key: new("@_user_2"), Id: &larkim.UserId{OpenId: new("ou_other")}, MentionedType: new("user"),
	})
	require.NoError(t, handle(ctx, denied))
	first := receive(t, requests)
	assert.Equal(t, map[string]string{
		"receive_id": "oc_unlisted",
		"msg_type":   "post",
		"content":    `{"zh_cn":{"content":[[{"tag":"text","text":"未授权。群 ID：oc_unlisted。"}]]}}`,
		"uuid":       first["uuid"],
	}, first)
	noticeKey := sha256.Sum256([]byte("flashclaw:feishu:access-notice\x00oc_unlisted\x00om_first"))
	assert.Equal(t, hex.EncodeToString(noticeKey[:16]), first["uuid"])
	finalKey := sha256.Sum256([]byte("om_first"))
	assert.NotEqual(t, hex.EncodeToString(finalKey[:16]), first["uuid"])

	denied.EventV2Base.Header.EventID = "redelivery"
	require.NoError(t, handle(ctx, denied))
	private := fixtureEvent(t)
	group := fixtureEvent(t)
	fixtureGroup(group.Event.Message)
	group.Event.Message.MessageId = new("om_allowed")
	group.Event.Message.Content = new(`{"text":"@_user_1 group question"}`)
	require.NoError(t, handle(ctx, private))
	require.NoError(t, handle(ctx, group))
	assert.ElementsMatch(t, []string{"oc_private", "oc_group"}, []string{receive(t, replies), receive(t, replies)})
	assert.ElementsMatch(t, []string{"hello", "group question"}, []string{receive(t, modelCalls), receive(t, modelCalls)})
	assert.ElementsMatch(t, []string{"om_first", "om_allowed"}, []string{receive(t, reactions), receive(t, reactions)})

	select {
	case <-firstReleased:
		t.Fatal("notice request finished before authorized turns completed")
	default:
	}

	for i, tc := range []struct {
		name   string
		change func(*larkim.P2MessageReceiveV1)
	}{
		// Keep the qualifying text and structured mention to exercise the message type gate.
		{"unlisted group image with structured bot mention", func(e *larkim.P2MessageReceiveV1) {
			e.Event.Message.MessageType = new("image")
			e.Event.Message.Content = new(`{"image_key":"img_v3_fixture","text":"@_user_1 synthetic user content"}`)
		}},
		{"unknown sender", func(e *larkim.P2MessageReceiveV1) { e.Event.Sender.SenderId.OpenId = new("ou_other") }},
		{"different bot", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.Mentions[0].Id.OpenId = new("ou_other") }},
		{"everyone", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.Mentions[0].Id.OpenId = new("all") }},
		{"unbound metadata", func(e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Content = new(`{"text":"@_user_10 synthetic user content"}`)
		}},
		{"raw placeholder", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.Mentions = nil }},
		{"raw display name", func(e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Content = new(`{"text":"@Bot synthetic user content"}`)
		}},
		{"mention only", func(e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Content = new(`{"text":" @_user_1  "}`)
		}},
		{"thread", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ThreadId = new("omt_thread") }},
		{"wrong app", func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.AppID = "cli_other" }},
		{"malformed chat ID", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ChatId = new("oc_bad-id") }},
		{"malformed source ID", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.MessageId = new("om_bad-id") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := noticeEvent(t)
			e.Event.Message.MessageId = new(fmt.Sprintf("om_rejected%d", i))
			tc.change(e)
			require.NoError(t, handle(ctx, e))
			in, key := classifyMessage(fixtureConfig, e)
			assert.Zero(t, in)
			assert.Zero(t, key)
		})
	}

	unblock()
	probe := noticeEvent(t)
	probe.Event.Message.MessageId = new("om_probe")
	require.NoError(t, handle(ctx, probe))
	second := receive(t, requests)
	assert.Equal(t, first["content"], second["content"])
	assert.NotEqual(t, first["uuid"], second["uuid"])

	// The FIFO worker cannot send the probe until it records the first
	// attempt's dedupe state and failure log.
	require.NoError(t, handle(ctx, denied))
	notices.mu.Lock()
	assert.Len(t, notices.seen, 2)
	assert.Empty(t, notices.pending)
	notices.mu.Unlock()
	entries := logs.FilterMessage("Feishu access notice delivery unconfirmed").All()
	require.NotEmpty(t, entries)
	assert.Equal(t, "Feishu access notice delivery unconfirmed", entries[0].Message)
	assert.Empty(t, entries[0].Context)

	q.close()
	assert.Empty(t, modelCalls)
	assert.Empty(t, replies)
	assert.Empty(t, reactions)
	mappings := storedFeishuScopes(t, store, b.cfg)
	var chats []string
	for _, mapped := range mappings {
		chats = append(chats, mapped.Identity.Chat)
	}
	assert.ElementsMatch(t, []string{"oc_private", "oc_group"}, chats)
}

func TestAccessNoticeDistinguishesMentionsFromText(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		key     string
		openID  string
		notice  bool
	}{
		{"structured other mention only", `{"text":"@_user_1 @_user_2"}`, "@_user_2", "ou_other", false},
		{"structured everyone only", `{"text":"@_user_1 @_all"}`, "@_all", "all", false},
		{"numbered everyone only", `{"text":"@_user_1 @_user_2"}`, "@_user_2", "all", false},
		{"unbound placeholder is text", `{"text":"@_user_1 @_user_20"}`, "@_user_2", "ou_other", true},
		{"missing identity leaves text", `{"text":"@_user_1 @_user_2"}`, "@_user_2", "", true},
		{"raw everyone spelling is text", `{"text":"@_user_1 @_all"}`, "", "", true},
		{"everyone prefix is text", `{"text":"@_user_1 @_all_suffix"}`, "@_all", "all", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := noticeEvent(t)
			e.Event.Message.Content = new(tc.content)
			if tc.key != "" {
				e.Event.Message.Mentions = append(e.Event.Message.Mentions, &larkim.MentionEvent{
					Key: new(tc.key), Id: &larkim.UserId{OpenId: new(tc.openID)},
				})
			}
			in, notice := classifyMessage(fixtureConfig, e)
			assert.Zero(t, in)
			if tc.notice {
				assert.Equal(t, messageKey{chat: "oc_unlisted", id: "om_first"}, notice)
			} else {
				assert.Zero(t, notice)
			}

			e.Event.Message.ChatId = new("oc_group")
			in, notice = classifyMessage(fixtureConfig, e)
			assert.Equal(t, "oc_group", in.chat)
			assert.NotEmpty(t, in.text)
			assert.Zero(t, notice)
		})
	}
}

func TestAccessNoticeSDKReceiptAndStableUUID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		success bool
	}{
		{"confirmed", http.StatusOK, `{"code":0,"data":{"message_id":"om_notice"}}`, true},
		{"HTTP failure", http.StatusBadGateway, `{"code":0,"data":{"message_id":"om_notice"}}`, false},
		{"API failure", http.StatusOK, `{"code":123,"msg":"synthetic remote details"}`, false},
		{"no receipt", http.StatusOK, `{"code":0,"data":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uuids := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					_, err := fmt.Fprint(w, `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`)
					assert.NoError(t, err)
					return
				}
				var body map[string]string
				if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
					uuids <- body["uuid"]
				}
				w.WriteHeader(tc.status)
				_, err := fmt.Fprint(w, tc.body)
				assert.NoError(t, err)
			}))
			defer server.Close()
			for range 2 {
				api := lark.NewClient("cli_noticereceipt", "synthetic-secret",
					lark.WithOpenBaseUrl(server.URL), lark.WithHttpClient(server.Client()), lark.WithLogger(quietSDK{}))
				ctx, cancel := context.WithTimeout(t.Context(), accessNoticeTimeout)
				err := sendAccessNotice(ctx, api, messageKey{chat: "oc_unlisted", id: "om_source"})
				cancel()
				if tc.success {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, "the Feishu access notice failed")
				}
			}
			first, second := receive(t, uuids), receive(t, uuids)
			assert.NotEmpty(t, first)
			assert.Equal(t, first, second)
		})
	}
}
