package telegram

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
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
		case "sendRichMessage":
			telegramOK(w, models.Message{ID: 2})
		default:
			t.Errorf("unexpected synthetic Telegram method %q", method)
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	if err != nil {
		t.Fatal(err)
	}
	modelHTTP := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"synthetic answer"}}]}`)
		return w.Result(), nil
	})}
	provider, err := model.NewOpenAI("https://model.invalid", "test-model", "test-model-key", "test prompt", modelHTTP)
	if err != nil {
		t.Fatal(err)
	}
	spans := make(chan *tracepb.Span, 2)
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
	recorder, err := tracing.New(config.Tracing{CaptureContent: true, PublicKey: "test-public", SecretKey: "test-secret"}, "", logger, exportHTTP)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(recorder.Close)
	ctx := recorder.Context(t.Context())
	key := conversation.Key{ChatID: 1}
	store := summaryTurnHistory{saved: make(chan conversation.Turn, 1)}
	session := conversation.New(provider, store, key)
	serveTurn(ctx, b, key, session, nil, nil, incoming{messageID: 1, text: "synthetic question"}, logger, nil)
	recorder.Close()
	delivery := logs.FilterMessage("Telegram reply acknowledged").All()
	if len(delivery) != 1 || len(spans) != 2 || len(store.saved) != 1 {
		t.Fatal("expected one saved and delivered turn with a single attempt")
	}
	turnID, _ := delivery[0].ContextMap()["turn_id"].(string)
	for range 2 {
		span := <-spans
		var id string
		for _, attr := range span.Attributes {
			if strings.HasSuffix(attr.Key, ".turn_id") {
				id = attr.Value.GetStringValue()
			}
		}
		if turnID == "" || id != turnID {
			t.Fatal("export and delivery logs do not share a turn ID")
		}
		if span.Name == "telegram.turn" && (len(span.Events) != 1 || span.Events[0].Name != "history.append") {
			t.Fatal("root turn is missing its persistence event")
		}
	}
}
