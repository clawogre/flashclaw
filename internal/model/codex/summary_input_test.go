package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestSummaryOperationsSendFullInput(t *testing.T) {
	large := strings.Repeat("雪", (2<<20)/3+1) + " end of large turn"
	for _, backend := range []string{"openai", "codex"} {
		for _, operation := range []string{"manual", "auto", "daily"} {
			for _, withImage := range []bool{false, true} {
				for _, status := range []int{http.StatusOK, http.StatusRequestEntityTooLarge, http.StatusBadRequest} {
					name := fmt.Sprintf("%s/%s/image=%t/status=%d", backend, operation, withImage, status)
					t.Run(name, func(t *testing.T) {
						testFullSummaryInput(t, backend, operation, large, withImage, status)
					})
				}
			}
		}
	}
}

func testFullSummaryInput(t *testing.T, backend, operation, large string, withImage bool, status int) {
	t.Helper()
	ctx := t.Context()
	key := conversation.Key{ChatID: 42}
	_, channels := storetest.Open(t, t.TempDir())
	bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	store, images := bound.History, bound.Images
	ctx = conversation.WithImageStore(ctx, images)
	var ids []string
	var wantURL string
	if withImage {
		var fixture bytes.Buffer
		require.NoError(t, png.Encode(&fixture, image.NewNRGBA(image.Rect(0, 0, 12, 5))))
		wantURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(fixture.Bytes())
		id, err := images.Put(ctx, &fixture)
		require.NoError(t, err)
		ids = []string{id}
	}

	const tail = "retained tail"
	const current = "current question"
	const answer = "fixture summary"
	newTurn := map[string]any{"id": 2, "user": tail, "new": true, "unfinished": true}
	if withImage {
		newTurn["image_ids"] = ids
	}
	daily, err := json.Marshal(map[string]any{
		"existing_daily": "- Earlier decision in the original language.",
		"turns": []map[string]any{
			{"id": 1, "user": large, "new": false, "unfinished": false},
			newTurn,
		},
	})
	require.NoError(t, err)
	calls := 0
	handler := func(w http.ResponseWriter, r *http.Request) {
		calls++
		var wire struct {
			Model        string
			Instructions string
			Messages     []json.RawMessage
			Input        []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Fatal(err)
		}
		items := wire.Input
		var prompt string
		if backend == "codex" {
			prompt = wire.Instructions
		} else {
			var system struct{ Content string }
			if len(wire.Messages) == 0 || json.Unmarshal(wire.Messages[0], &system) != nil {
				t.Fatal("missing system message")
			}
			prompt, items = system.Content, wire.Messages[1:]
		}
		if wire.Model != "fixture-unknown-model" {
			t.Fatal("model was changed")
		}
		if calls == 2 && operation == "auto" && status == http.StatusOK {
			contains := func(text string) bool {
				return slices.ContainsFunc(items, func(item json.RawMessage) bool { return bytes.Contains(item, []byte(text)) })
			}
			if contains("end of large turn") || !contains(current) {
				t.Fatal("reply did not use refreshed context")
			}
		} else {
			wantPrompt := conversation.CompactionPrompt
			if operation == "daily" {
				wantPrompt = conversation.MemorySummaryPrompt
				for _, text := range []string{
					"输出一个 JSON 对象数组，不要加代码围栏。",
					"只从标记为新增的材料中提取记忆",
					"一件事写一条，不是一个细节写一条",
					"type、title、body、refs",
					"将来通常会分开查找时才拆条",
					"区分提出这项要求的原因和当前的实现方式",
					"追加一条明确的澄清",
					"file:// 或 image:// 完整引用",
				} {
					if !strings.Contains(prompt, text) {
						t.Errorf("daily memory prompt is missing %q", text)
					}
				}
				if withImage {
					wantPrompt += conversation.DailyMemoryImagePrompt
					for _, text := range []string{
						"先按顺序列出 image_ids 对应的图片，再按顺序列出 retrieved_image_ids 对应的图片",
						"在 refs 中原样保留该附件的 image:// 引用",
					} {
						if !strings.Contains(prompt, text) {
							t.Errorf("daily image prompt is missing %q", text)
						}
					}
				}
				if prompt != wantPrompt {
					t.Error("wrong daily memory request prompt")
				}
			}
			if !strings.HasPrefix(prompt, wantPrompt) || len(items) != 1+len(ids) {
				t.Fatalf("wrong request prompt or item count %d", len(items))
			}
			var message struct{ Content json.RawMessage }
			if err := json.Unmarshal(items[0], &message); err != nil {
				t.Fatal(err)
			}
			var transcript string
			if backend == "codex" {
				var parts []struct{ Type, Text string }
				if err := json.Unmarshal(message.Content, &parts); err != nil || len(parts) != 1 || parts[0].Type != "input_text" {
					t.Fatalf("wrong Codex transcript content: %v", err)
				}
				transcript = parts[0].Text
			} else if err := json.Unmarshal(message.Content, &transcript); err != nil {
				t.Fatal(err)
			}
			if operation == "daily" {
				if transcript != string(daily) {
					t.Fatal("daily transcript was changed")
				}
			} else {
				var raw struct {
					Turns []struct {
						User, Assistant string
						ImageIDs        []string `json:"image_ids"`
					}
				}
				if err := json.Unmarshal([]byte(transcript), &raw); err != nil {
					t.Fatal(err)
				}
				wantTurns := 1
				if operation == "manual" {
					wantTurns = 2
				}
				if len(raw.Turns) != wantTurns || raw.Turns[0].User != large || raw.Turns[0].Assistant != "old answer" ||
					strings.Join(raw.Turns[0].ImageIDs, ",") != strings.Join(ids, ",") ||
					(wantTurns == 2 && raw.Turns[1].User != tail) {
					t.Fatalf("wrong compaction transcript, %d turns", len(raw.Turns))
				}
			}
			if withImage {
				imageType := "image_url"
				if backend == "codex" {
					imageType = "input_image"
				}
				var attachment struct {
					Content []struct {
						Type, Text string
						URL        json.RawMessage `json:"image_url"`
					}
				}
				if err := json.Unmarshal(items[1], &attachment); err != nil || len(attachment.Content) != 2 ||
					attachment.Content[0].Text != "Historical attachment: image://"+ids[0] ||
					attachment.Content[1].Type != imageType ||
					!bytes.Contains(attachment.Content[1].URL, []byte(wantURL)) {
					t.Fatalf("missing complete native attachment or label: %v", err)
				}
			}
			if status != http.StatusOK {
				w.WriteHeader(status)
				if status == http.StatusBadRequest {
					if _, err := fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"fixture limit"}}`); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
				return
			}
		}
		if backend == "codex" {
			emitCompletion(w, followUpTestAnswer(answer))
		} else {
			if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, answer); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		}
	}
	type summaryProvider interface {
		conversation.Model
		SummarizeMemory(context.Context, string, string) (string, error)
		SummarizeDailyMemoryWithImages(context.Context, string, []string) (string, error)
	}
	var provider summaryProvider
	budget := model.ImageRequestBudget{MaxBytes: 1024}
	if backend == "codex" {
		p := syntheticCodex(t, false, handler)
		p.name = "fixture-unknown-model"
		provider = p.WithImageRequestBudget(budget)
	} else {
		p, err := model.NewOpenAI("https://upstream.invalid", "fixture-unknown-model", testAPIKey, "fixture system",
			&http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				w := httptest.NewRecorder()
				handler(w, r)
				return w.Result(), nil
			})})
		require.NoError(t, err)
		provider = p.WithImageRequestBudget(budget)
	}

	var operationErr error
	if operation == "daily" {
		var got string
		if withImage {
			got, operationErr = provider.SummarizeDailyMemoryWithImages(ctx, string(daily), ids)
		} else {
			got, operationErr = provider.SummarizeMemory(ctx, "day", string(daily))
		}
		if status == http.StatusOK && got != answer {
			t.Fatalf("summary = %q, err = %v", got, operationErr)
		}
	} else {
		var first int64
		if withImage {
			first, err = store.BeginImageTurn(ctx, key, large, "", ids)
		} else {
			first, err = store.BeginTurn(ctx, key, large)
		}
		require.NoError(t, err)
		require.NoError(t, store.FinishTurn(ctx, key, first, "old answer"))
		last, err := store.BeginTurn(ctx, key, tail)
		require.NoError(t, err)
		require.NoError(t, store.FinalizeUnfinishedEpochTurn(ctx, key, last))
		session := conversation.New(provider, store, key)
		if operation == "manual" {
			_, operationErr = session.Compact(ctx)
		} else {
			_, operationErr = session.Reply(ctx, current)
		}
		state, loadErr := store.LoadContext(ctx, key)
		require.NoError(t, loadErr)
		wantThrough, wantSummary := int64(0), ""
		if status == http.StatusOK {
			wantThrough, wantSummary = first, answer
			if operation == "manual" {
				wantThrough = last
			}
		}
		if state.ThroughID != wantThrough || state.Summary != wantSummary {
			t.Fatalf("wrong checkpoint: %+v", state)
		}
	}
	wantCalls := 1
	if operation == "auto" && status == http.StatusOK {
		wantCalls = 2
	}
	if calls != wantCalls || (status == http.StatusOK && operationErr != nil) ||
		(status != http.StatusOK && !errors.Is(operationErr, conversation.ErrCompactionInputTooLarge)) {
		t.Fatalf("calls = %d, want %d, error = %v", calls, wantCalls, operationErr)
	}
}
