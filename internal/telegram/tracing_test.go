package telegram

import (
	"compress/gzip"
	"encoding/json"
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
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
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
	if err != nil {
		t.Fatal(err)
	}
	taskRounds := 0
	modelHTTP := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		var req struct {
			Messages []conversation.Message
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		for _, tool := range req.Tools {
			if tool.Function.Name != "start_background_task" {
				continue
			}
			taskRounds++
			if taskRounds == 1 {
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"launch1","type":"function","function":{"name":"start_background_task","arguments":"{\"description\":\"Test launch\",\"steps\":[{\"name\":\"Fixture\",\"command\":\"printf fixture-command test-secret\"}]}"}}]},"finish_reason":"tool_calls"}]}`)
				return w.Result(), nil
			}
			if last := req.Messages[len(req.Messages)-1]; last.Role != "tool" || last.Content != `{"task_id":1}` {
				t.Errorf("model did not receive the durable task ID: %+v", last)
			}
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"synthetic answer"},"finish_reason":"stop"}]}`)
		return w.Result(), nil
	})}
	provider, err := model.NewOpenAI("https://model.invalid", "test-model", "test-model-key", "test prompt", modelHTTP)
	if err != nil {
		t.Fatal(err)
	}
	wantSpans := map[string]int{
		"telegram.turn/telegram.turn":             1,
		"telegram.turn/model.complete":            1,
		"telegram.compact/telegram.compact":       1,
		"telegram.compact/model.compaction":       1,
		"telegram.new/telegram.new":               1,
		"telegram.task_start/telegram.task_start": 1,
		"telegram.task_start/model.complete":      2,
	}
	const spanCount = 8
	spans := make(chan *tracepb.Span, spanCount)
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
	store := openContextTestStore(t)
	session := conversation.New(provider, store, key)
	serveTurn(ctx, b, key, session, nil, nil, incoming{messageID: 1, text: strings.Repeat("synthetic question ", 8)}, logger, nil)
	delivery := logs.FilterMessage("Telegram reply acknowledged").All()
	if _, saved := loadContextTestTurns(t, store, key); len(delivery) != 1 || len(saved) != 1 {
		t.Fatal("expected one saved and delivered turn")
	}
	serveContextCommand(ctx, b, key, session, commandCompact, logger)
	serveContextCommand(ctx, b, key, session, commandNew, logger)
	owner := tasks.Owner{ChatID: key.ChatID, UserID: 700}
	manager, err := tasks.New(ctx, owner, store, t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	serveTurn(ctx, b, key, session, nil, nil, incoming{
		messageID: 2, text: "run a fixture task",
		launch: &taskLaunch{manager: manager, Launch: tasks.Launch{Scope: tasks.Scope{Owner: owner}, MessageID: 2}},
	}, logger, nil)
	if taskRounds != 2 {
		t.Errorf("expected two launch model requests, got %d", taskRounds)
	}
	recorder.Close()
	if got := len(spans); got != spanCount {
		t.Fatalf("exported %d spans, want %d", got, spanCount)
	}

	turnID, _ := delivery[0].ContextMap()["turn_id"].(string)
	var launchInput, launchOutput, launchCommand, launchReplay bool
	for range spanCount {
		span := <-spans
		var id, traceName, input, output string
		for _, attr := range span.Attributes {
			switch attr.Key {
			case "langfuse.trace.name":
				traceName = attr.Value.GetStringValue()
			case "langfuse.observation.metadata.turn_id":
				id = attr.Value.GetStringValue()
			case "langfuse.observation.input":
				input = attr.Value.GetStringValue()
			case "langfuse.observation.output":
				output = attr.Value.GetStringValue()
			}
		}
		name := traceName + "/" + span.Name
		wantSpans[name]--
		if wantSpans[name] < 0 {
			t.Fatalf("unexpected span %q", name)
		}
		if name == "telegram.task_start/model.complete" {
			if strings.Contains(input, "test-secret") || strings.Contains(output, "test-secret") {
				t.Error("task tool trace exposed a known fixture secret")
			}
			launchInput = launchInput || strings.Contains(input, "run a fixture task")
			launchCommand = launchCommand || strings.Contains(output, "printf fixture-command")
			launchReplay = launchReplay || strings.Contains(input, "printf fixture-command") && strings.Contains(input, "task_id")
			launchOutput = launchOutput || strings.Contains(output, "synthetic answer")
		}
		if traceName == "telegram.turn" && (turnID == "" || id != turnID) {
			t.Fatal("export and delivery logs do not share a turn ID")
		}
		if (span.Name == "telegram.turn" || span.Name == "telegram.task_start") &&
			(len(span.Events) != 2 || span.Events[0].Name != "history.begin" || span.Events[1].Name != "history.finish") {
			t.Fatal("root turn is missing its persistence events")
		}
	}
	if !launchInput || !launchOutput || !launchCommand || !launchReplay {
		t.Fatal("launch generations lack recorded input, output, or tool round-trip")
	}
}
