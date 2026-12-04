package telegram

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

func TestTraceTelegramDeliveryCorrelation(t *testing.T) {
	opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		switch method {
		case "setMessageReaction", "sendChatAction":
			telegramOK(w, true)
		case "sendRichMessage", "sendMessage", "editMessageText":
			telegramOK(w, models.Message{ID: 2})
		default:
			t.Errorf("unexpected synthetic Telegram method %q", method)
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	key := conversation.Key{ChatID: -101, ThreadID: int(^uint(0) >> 1)}
	queue := newTopicInbox()
	var snapshot debugSnapshot
	modelHTTP := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		snapshot = queue.takeDebugSnapshot(key, 2)
		w := httptest.NewRecorder()
		if _, err := io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"synthetic answer"},"finish_reason":"stop"}]}`); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
		return w.Result(), nil
	})}
	provider, err := model.NewOpenAI("https://model.invalid", "test-model", "test-model-key", "test prompt", modelHTTP)
	require.NoError(t, err)
	suffix := "/#" + strconv.Itoa(key.ThreadID)
	longTitle := strings.Repeat("雨", 170)
	longTraceName := strings.Repeat("雨", 160-len(suffix)) + suffix
	wantTraceNames := map[string]string{
		"telegram.turn":    "项目讨论" + suffix,
		"model.complete":   "项目讨论" + suffix,
		"telegram.compact": longTraceName,
		"model.compaction": longTraceName,
		"telegram.new":     "telegram.new",
	}
	spans := make(chan *tracepb.Span, len(wantTraceNames))
	exportHTTP := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		data, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		packet := new(collector.ExportTraceServiceRequest)
		if err := proto.Unmarshal(data, packet); err != nil {
			return nil, err
		}
		for _, resource := range packet.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					select {
					case spans <- span:
					default:
						t.Error("unexpected additional span")
					}
				}
			}
		}
		return httptest.NewRecorder().Result(), nil
	})}
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	recorder, err := tracing.New(config.Tracing{CaptureContent: true, PublicKey: "test-public", SecretKey: "test-secret"}, t.TempDir(), logger, exportHTTP)
	require.NoError(t, err)
	t.Cleanup(recorder.Close)
	ctx := recorder.Context(t.Context())
	store := openContextTestStore(t)
	label := &chatTraceName{chatID: key.ChatID, store: store}
	label.observeMessage(ctx, &models.Message{Chat: models.Chat{Type: models.ChatTypeSupergroup, IsForum: true, Title: "项目讨论"}})
	session := conversation.New(provider, store, key)
	named := context.WithValue(ctx, chatTraceNameKey{}, label)
	serveTurn(named, b, key, session, queue, incoming{messageID: 1, text: strings.Repeat("synthetic question ", 8)}, logger, nil, nil)
	delivery := logs.FilterMessage("Telegram reply acknowledged").All()
	_, saved := loadContextTestTurns(t, store, key)
	require.Len(t, delivery, 1)
	require.Len(t, saved, 1)
	require.True(t, snapshot.active)
	require.Equal(t, debugModel, snapshot.phase)
	require.Equal(t, saved[0].ID, snapshot.turn.rowID)
	require.NotEmpty(t, snapshot.turn.traceID)
	label.observeMessage(ctx, &models.Message{Chat: models.Chat{Type: models.ChatTypeSupergroup, IsForum: true, Title: longTitle}})
	serveContextCommand(named, b, key, session, commandCompact, logger)
	untitled := &chatTraceName{chatID: key.ChatID, forum: true, checked: true}
	serveContextCommand(context.WithValue(ctx, chatTraceNameKey{}, untitled), b, key, session, commandNew, logger)
	recorder.Close()
	if got := len(spans); got != len(wantTraceNames) {
		t.Fatalf("exported %d spans, want %d", got, len(wantTraceNames))
	}

	turnID, _ := delivery[0].ContextMap()["turn_id"].(string)
	require.Equal(t, turnID, snapshot.turn.logID)
	for range len(wantTraceNames) {
		span := <-spans
		want, ok := wantTraceNames[span.Name]
		if !ok {
			t.Fatalf("unexpected span %q", span.Name)
		}
		delete(wantTraceNames, span.Name)
		var id, traceName string
		for _, attr := range span.Attributes {
			switch attr.Key {
			case "langfuse.trace.name":
				traceName = attr.Value.GetStringValue()
			case "langfuse.observation.metadata.turn_id":
				id = attr.Value.GetStringValue()
			}
		}
		if traceName != want {
			t.Errorf("span %q has trace name %q, want %q", span.Name, traceName, want)
		}
		if span.Name != "telegram.turn" && span.Name != "model.complete" {
			continue
		}
		require.Equal(t, snapshot.turn.traceID, hex.EncodeToString(span.TraceId))
		if turnID == "" || id != turnID {
			t.Fatal("export and delivery logs do not share a turn ID")
		}
		if span.Name == "telegram.turn" && (len(span.Events) != 2 || span.Events[0].Name != "history.begin" || span.Events[1].Name != "history.finish") {
			t.Fatal("root turn is missing its persistence events")
		}
	}
}
