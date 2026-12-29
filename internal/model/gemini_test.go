package model

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

const geminiFixtureKey = "synthetic-google-fixture"
const geminiFixtureReply = `{"candidates":[{"content":{"role":"model","parts":[{"text":"final "}]}}]}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"reply","thoughtSignature":"RklOQUw="}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":2,"thoughtsTokenCount":3,"totalTokenCount":17}}`

func geminiFixtureTransport(t *testing.T, respond func(*http.Request) (*http.Response, error)) *Gemini {
	t.Helper()
	g, err := NewGemini(geminiFixtureKey, &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "generativelanguage.googleapis.com", r.URL.Host)
		assert.Equal(t, geminiFixtureKey, r.Header.Get("x-goog-api-key"))
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.NotContains(t, r.URL.String(), geminiFixtureKey)
		return respond(r)
	})})
	require.NoError(t, err)
	return g
}

func TestGeminiPreservesRequestAndReplyContentMatchingAPIKey(t *testing.T) {
	const input = "Request fixture: " + geminiFixtureKey
	const output = "Reply fixture: " + geminiFixtureKey
	requests := 0
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		requests++
		defer r.Body.Close()
		var request struct {
			Contents []struct{ Parts []struct{ Text string } }
		}
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) &&
			assert.Len(t, request.Contents, 1) && assert.Len(t, request.Contents[0].Parts, 1) {
			assert.Equal(t, input, request.Contents[0].Parts[0].Text)
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":%q}]},\"finishReason\":\"STOP\"}]}\n\n", output)
		return w.Result(), nil
	})
	p, err := g.NewModel("gemini-2.5-flash", "")
	require.NoError(t, err)
	reply, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: input}})
	require.NoError(t, err)
	assert.Equal(t, 1, requests)
	assert.Equal(t, output, reply)
}

func TestGeminiCatalog(t *testing.T) {
	var pages []string
	var fail, loop bool
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/v1beta/models", r.URL.Path)
		assert.Equal(t, "100", r.URL.Query().Get("pageSize"))
		token := r.URL.Query().Get("pageToken")
		pages = append(pages, token)
		w := httptest.NewRecorder()
		switch {
		case fail:
			w.Header().Set("Location", "https://redirect.invalid/"+geminiFixtureKey)
			w.WriteHeader(http.StatusTemporaryRedirect)
		case token == "":
			_, _ = io.WriteString(w, `{"nextPageToken":"second+/=","models":[
				{"name":"models/gemini-3-pro","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-3-pro-image","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-flash-preview-tts","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-embedding-001","supportedGenerationMethods":["embedContent"]},
				{"name":"models/gemini-2.5-flash-native-audio","supportedGenerationMethods":["bidiGenerateContent"]},
				{"name":"models/gemini-catalog-only","supportedGenerationMethods":["countTokens"]},
				{"name":"models/imagen-4","supportedGenerationMethods":["predict"]}]}`)
		case loop:
			_, _ = io.WriteString(w, `{"nextPageToken":"second+/="}`)
		default:
			_, _ = io.WriteString(w, `{"models":[{"name":"gemini-3-pro","supportedGenerationMethods":["generateContent"]},
				{"name":"models/gemini-2.5-flash","supportedGenerationMethods":["generateContent"]}]}`)
		}
		return w.Result(), nil
	})
	manual := g.ModelID(" models/gemini-manual ")
	catalog := NewCatalog([]string{manual, "gemini-catalog-only"}, g.DiscoverModels)
	fail = true
	entries, cached, err := catalog.List(t.Context())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), geminiFixtureKey)
	assert.False(t, cached)
	require.Len(t, entries, 2)
	assert.Equal(t, "gemini-manual", entries[1].ID)

	pages = nil
	fail = false
	entries, cached, err = catalog.List(t.Context())
	require.NoError(t, err)
	assert.False(t, cached)
	assert.Equal(t, []string{"", "second+/="}, pages)
	want := []CatalogEntry{{ID: "gemini-2.5-flash"}, {ID: "gemini-2.5-flash-native-audio"}, {ID: "gemini-2.5-flash-preview-tts"}, {ID: "gemini-3-pro"}, {ID: "gemini-3-pro-image"}, {ID: "gemini-catalog-only"}, {ID: "gemini-embedding-001"}, {ID: "gemini-manual"}, {ID: "imagen-4"}}
	assert.Equal(t, want, entries)

	loop = true
	entries, cached, err = catalog.List(t.Context())
	require.ErrorContains(t, err, "page token")
	assert.True(t, cached)
	for i := range want {
		want[i].Stale = want[i].ID != manual
	}
	assert.Equal(t, want, entries)
}

func TestGeminiCatalogAndInferenceRequestTimeouts(t *testing.T) {
	type observedRequest struct {
		method   string
		started  time.Time
		deadline time.Time
	}
	var observed []observedRequest
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		require.True(t, ok, "Gemini requests must carry an explicit deadline")
		observed = append(observed, observedRequest{method: r.Method, started: time.Now(), deadline: deadline})
		w := httptest.NewRecorder()
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"models":[]}`)
		} else {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
		}
		return w.Result(), nil
	})

	_, err := g.catalogPage(t.Context(), "")
	require.NoError(t, err)
	_, err = g.chat(t.Context(), []byte(`{}`), "model.complete", "gemini-2.5-flash", 0,
		func(openAIChoice) error { return nil })
	require.NoError(t, err)
	require.Len(t, observed, 2)
	assert.Equal(t, http.MethodGet, observed[0].method)
	assert.WithinDuration(t, observed[0].started.Add(geminiCatalogRequestTimeout), observed[0].deadline, time.Second)
	assert.Equal(t, http.MethodPost, observed[1].method)
	assert.WithinDuration(t, observed[1].started.Add(InferenceRequestTimeout), observed[1].deadline, time.Second)
}

func TestGeminiCatalogPageLimit(t *testing.T) {
	pages := 0
	g := geminiFixtureTransport(t, func(*http.Request) (*http.Response, error) {
		pages++
		w := httptest.NewRecorder()
		_, _ = fmt.Fprintf(w, `{"nextPageToken":"page-%d"}`, pages)
		return w.Result(), nil
	})
	_, err := g.DiscoverModels(t.Context())
	require.ErrorContains(t, err, "page limit")
	assert.Equal(t, geminiCatalogPages, pages)
}

func TestGeminiStreamingImageAndToolContinuation(t *testing.T) {
	const thought = `{"text":"Public summary\n","thought":true,"thoughtSignature":"VEhPVUdIVA=="}`
	const moreThought = `{"text":"Second line","thought":true}`
	const signedText = `{"text":"Working. ","thoughtSignature":"VEVYVA=="}`
	const first = `{"functionCall":{"id":"first","name":"lookup","args":{"q":"one"}},"thoughtSignature":"Q0FMTC0x"}`
	const second = `{"functionCall":{"id":"second","name":"lookup","args":{"q":"two"}}}`
	const third = `{"functionCall":{"name":"lookup","args":{"q":"three"},"willContinue":false},"thoughtSignature":"Q0FMTC0z"}`
	var requests, progress []string
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "sse", r.URL.Query().Get("alt"))
		assert.NotNil(t, r.Body)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		defer r.Body.Close()
		requests = append(requests, string(raw))
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		switch len(requests) {
		case 1:
			assert.Equal(t, "/v1beta/models/gemini-3-pro:streamGenerateContent", r.URL.Path)
			_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[%s,%s,%s]}}]}\n\n", thought, signedText, first)
			_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[%s,%s]},\"finishReason\":\"STOP\"}]}\n\n", moreThought, second)
		case 2:
			assert.Equal(t, []string{"Public summary\nSecond line", "Working. "}, progress)
			_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[%s]},\"finishReason\":\"STOP\"}]}\n\n", third)
		default:
			_, _ = fmt.Fprintf(w, "data: %s\n\n", geminiFixtureReply)
		}
		return w.Result(), nil
	})
	p, err := g.NewModel("models/gemini-3-pro", "fixture instructions")
	require.NoError(t, err)
	tool := &openAIToolStub{}
	p.tools = tool
	key := conversation.Key{ChatID: 38, ThreadID: 4}
	_, channels := storetest.Open(t, t.TempDir())
	fixture := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	history, images := fixture.History, fixture.Images
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewGray(image.Rect(0, 0, 8, 8))))
	ctx := conversation.WithImageStore(t.Context(), images)
	imageID, err := images.Put(ctx, &pixels)
	require.NoError(t, err)

	ctx = conversation.WithReasoningSummarySink(ctx, func(text string) { progress = append(progress, text) })
	ctx = conversation.WithToolRoundTextSink(ctx, func(text string) { progress = append(progress, text) })
	reply, err := conversation.New(p, history, key).ReplyWithImageID(ctx, "fixture photo", imageID, images)
	require.NoError(t, err)
	assert.Equal(t, "final reply", reply)
	assert.Equal(t, []string{"Public summary\nSecond line", "Working. "}, progress)
	assert.Equal(t, []string{`{"q":"one"}`, `{"q":"two"}`, `{"q":"three"}`}, tool.calls)
	require.Len(t, requests, 3)
	for _, request := range requests {
		assert.Contains(t, request, `"thinkingConfig":{"includeThoughts":true}`)
	}
	assert.Contains(t, requests[0], `"systemInstruction":{"parts":[{"text":"fixture instructions"}]}`)
	assert.Contains(t, requests[0], `"parametersJsonSchema":{"type":"object"}`)
	assert.Contains(t, requests[0], `"inlineData":{"data":"`)
	assert.Contains(t, requests[0], `"mimeType":"image/`)
	assert.Contains(t, requests[0], "fixture photo")
	assert.NotContains(t, requests[0], geminiFixtureKey)
	assert.NotContains(t, requests[0], "thoughtSignature")

	var wire struct {
		Contents []struct {
			Role  string
			Parts []json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal([]byte(requests[1]), &wire))
	require.Len(t, wire.Contents, 3)
	assert.Equal(t, "model", wire.Contents[1].Role)
	assert.Equal(t, []json.RawMessage{json.RawMessage(thought), json.RawMessage(signedText), json.RawMessage(first), json.RawMessage(moreThought), json.RawMessage(second)}, wire.Contents[1].Parts)
	assert.Equal(t, "user", wire.Contents[2].Role)
	require.Len(t, wire.Contents[2].Parts, 2)
	for i, id := range []string{"first", "second"} {
		assert.Contains(t, string(wire.Contents[2].Parts[i]), `"id":"`+id+`"`)
		assert.Contains(t, string(wire.Contents[2].Parts[i]), `"name":"lookup"`)
		assert.Contains(t, string(wire.Contents[2].Parts[i]), "result for")
	}
	assert.Contains(t, requests[2], third)
	assert.Contains(t, requests[2], first)
	assert.NotContains(t, requests[2], "RklOQUw=")

	other, err := g.NewModel("gemini-2.5-flash", "fixture instructions")
	require.NoError(t, err)
	reply, err = conversation.New(other, history, key).Reply(ctx, "new Gemini family")
	require.NoError(t, err)
	assert.Equal(t, "final reply", reply)
	require.Len(t, requests, 4)
	assert.Contains(t, requests[3], "fixture photo")
	assert.Contains(t, requests[3], "final reply")
	assert.Contains(t, requests[3], "result for")
	assert.NotContains(t, requests[3], `"functionCall"`)
	assert.NotContains(t, requests[3], "thoughtSignature")

	var openAIWire []byte
	client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "compatible.invalid", r.URL.Host)
		assert.Empty(t, r.Header.Get("x-goog-api-key"))
		defer r.Body.Close()
		openAIWire, err = io.ReadAll(r.Body)
		w := httptest.NewRecorder()
		_, _ = io.WriteString(w, finalOpenAIResponse)
		return w.Result(), err
	})}
	compatible, err := NewOpenAI("https://compatible.invalid", "fixture-model", "fixture-compatible", "", client)
	require.NoError(t, err)
	_, err = conversation.New(compatible, history, key).Reply(ctx, "other provider")
	require.NoError(t, err)
	assert.Contains(t, string(openAIWire), "fixture photo")
	assert.Contains(t, string(openAIWire), "final reply")
	assert.Contains(t, string(openAIWire), "result for")
	assert.NotContains(t, string(openAIWire), "thoughtSignature")
	assert.NotContains(t, string(openAIWire), "Public summary")
}

func TestGeminiRejectsUnsafeToolBatches(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, finish string
	}{
		{"missing signature", "", "STOP"},
		{"unsuccessful finish", `,"thoughtSignature":"YQ=="`, "MAX_TOKENS"},
		{"truncated stream", `,"thoughtSignature":"YQ=="`, ""},
		{"invalid function name", `,"thoughtSignature":"YQ=="`, "STOP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "lookup"
			if tc.name == "invalid function name" {
				name = "invalid name"
			}
			g := geminiFixtureTransport(t, func(*http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":%q,\"args\":{}}%s}]},\"finishReason\":%q}]}\n\n", name, tc.suffix, tc.finish)
				return w.Result(), nil
			})
			p, err := g.NewModel("gemini-3-flash", "")
			require.NoError(t, err)
			tool := &openAIToolStub{}
			p.tools = tool
			var reports [][2]string
			ctx := tools.WithInvalidToolCallSink(t.Context(), func(name, args string) {
				reports = append(reports, [2]string{name, args})
			})
			_, err = p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
			if tc.finish == "STOP" {
				require.ErrorIs(t, err, errInvalidOpenAIToolCall)
				assert.Equal(t, [][2]string{{name, `{}`}}, reports)
			} else {
				require.ErrorIs(t, err, errGeminiStream)
				assert.Empty(t, reports)
			}
			assert.Empty(t, tool.calls)
		})
	}
}

func TestGeminiRejectsIncompleteToolBatches(t *testing.T) {
	const bufferedCall = "data: " + `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"q":"first"}},"thoughtSignature":"YQ=="}]}}]}` + "\n\n"
	const stop = "data: " + `{"candidates":[{"finishReason":"STOP"}]}` + "\n\n"
	for _, tc := range []struct {
		name, tail string
		want       error
	}{
		{"named error after STOP", stop + "event: error\ndata: {\"message\":\"fixture unavailable\"}\n\n", errGeminiStream},
		{"named error without data after STOP", stop + "event: error\n\n", errGeminiStream},
		{"JSON error after STOP", stop + "data: {\"error\":{\"message\":\"fixture unavailable\"}}\n\n", errGeminiStream},
		{"unterminated frame after STOP", stop + "data: {\"usageMetadata\":{}}\n", errGeminiStream},
		{"unterminated empty data after STOP", stop + "data:\n", errGeminiStream},
		{"STOP with partialArgs", geminiToolStop(`"args":{},"partialArgs":[]`), errInvalidOpenAIToolCall},
		{"STOP with willContinue", geminiToolStop(`"args":{},"willContinue":true`), errInvalidOpenAIToolCall},
		{"STOP with null willContinue", geminiToolStop(`"args":{},"willContinue":null`), errInvalidOpenAIToolCall},
		{"STOP with null args", geminiToolStop(`"args":null`), errInvalidOpenAIToolCall},
		{"STOP with array args", geminiToolStop(`"args":[]`), errInvalidOpenAIToolCall},
		{"STOP with duplicate args members", geminiToolStop(`"args":{"q":"one","q":"two"}`), errGeminiStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			g := geminiFixtureTransport(t, func(*http.Request) (*http.Response, error) {
				requests++
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, bufferedCall+tc.tail)
				return w.Result(), nil
			})
			p, err := g.NewModel("gemini-3-flash", "")
			require.NoError(t, err)
			tool := &openAIToolStub{}
			p.tools = tool
			_, err = p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
			require.ErrorIs(t, err, tc.want)
			assert.Empty(t, tool.calls)
			assert.Equal(t, 1, requests)
		})
	}
}

func geminiToolStop(fields string) string {
	return "data: " + `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup",` +
		fields + `}}]},"finishReason":"STOP"}]}` + "\n\n"
}

func TestGeminiToolFreeRequestLimit(t *testing.T) {
	var sentSizes []int
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return nil, err
		}
		sentSizes = append(sentSizes, int(n))
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", geminiFixtureReply)
		return w.Result(), nil
	})
	p, err := g.NewModel("gemini-3-flash", "")
	require.NoError(t, err)
	r := openAIRequest{gemini: true, Messages: []openAIMessage{textMessage("system", ""), textMessage("user", "x")}}
	base, err := r.marshalWireRequest()
	require.NoError(t, err)
	const limit = 1 << 20
	p.WithImageRequestBudget(ImageRequestBudget{MaxBytes: limit})
	exact := strings.Repeat("x", limit-len(base)+1)

	t.Run("chat at limit", func(t *testing.T) {
		reply, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: exact}})
		require.NoError(t, err)
		assert.Equal(t, "final reply", reply)
		assert.Equal(t, []int{limit}, sentSizes)
	})
	t.Run("chat over limit", func(t *testing.T) {
		_, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: exact + "x"}})
		require.ErrorIs(t, err, ErrChatRequestTooLarge)
		assert.Equal(t, []int{limit}, sentSizes)
	})
	t.Run("unbounded text summary", func(t *testing.T) {
		reply, err := p.Summarize(t.Context(), exact+"x")
		require.NoError(t, err)
		assert.Equal(t, "final reply", reply)
		require.Len(t, sentSizes, 2)
		assert.Greater(t, sentSizes[1], limit)
	})
}

func TestGeminiShellCompletionRespectsInlineWireLimit(t *testing.T) {
	var size, posts int
	var sentEvent bool
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		size, posts = len(raw), posts+1
		sentEvent = bytes.Contains(raw, []byte("synthetic-job"))
		require.True(t, bytes.Contains(raw, []byte(`"inlineData"`)), "fixture must include inline image data")
		return copilotFixtureResponse(http.StatusOK, "text/event-stream", "data: "+geminiFixtureReply+"\n\n"), nil
	})
	p, err := g.NewModel("gemini-3-flash", "x")
	require.NoError(t, err)
	key := conversation.Key{ChatID: 38}
	_, channels := storetest.Open(t, t.TempDir())
	fixture := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewGray(image.Rect(0, 0, 8, 8))))
	id, err := fixture.Images.Put(t.Context(), &pixels)
	require.NoError(t, err)
	session := conversation.New(p, fixture.History, key)
	_, err = session.ReplyWithImageID(t.Context(), "fixture", id, fixture.Images)
	require.NoError(t, err)
	base := size
	require.NoError(t, session.Reset(t.Context()))

	claims := 0
	ctx := conversation.WithRecordedShellCompletionSource(t.Context(), func(_ context.Context, _ int64, _ int) ([]conversation.ShellCompletion, error) {
		claims++
		return []conversation.ShellCompletion{{ID: "synthetic-job", State: "exited"}}, nil
	})
	for _, room := range []int{100, 1024} {
		p.prompt = strings.Repeat("x", geminiInlineLimit-base-room+1)
		_, err := session.ReplyWithImageID(ctx, "fixture", id, fixture.Images)
		require.NoError(t, err)
		require.LessOrEqual(t, size, geminiInlineLimit)
		if room == 100 {
			require.Zero(t, claims)
			require.False(t, sentEvent)
		} else {
			require.Equal(t, 1, claims)
			require.True(t, sentEvent)
		}
		require.NoError(t, session.Reset(t.Context()))
	}
	require.Equal(t, 3, posts)
}

func TestGeminiCancellation(t *testing.T) {
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected provider request")
	})
	p, err := g.NewModel("gemini-3-pro", "")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestGeminiTraceKeepsUsageWithoutSignatures(t *testing.T) {
	g := geminiFixtureTransport(t, func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", geminiFixtureReply)
		return w.Result(), nil
	})

	var mu sync.Mutex
	var generations []map[string]string
	exporter := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		raw, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		assert.NotContains(t, string(raw), geminiFixtureKey)
		assert.NotContains(t, string(raw), "RklOQUw=")
		var packet collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(raw, &packet); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, resource := range packet.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					if span.Name == "model.complete" {
						fields := make(map[string]string)
						for _, field := range span.Attributes {
							fields[field.Key] = field.Value.GetStringValue()
						}
						generations = append(generations, fields)
					}
				}
			}
		}
		return httptest.NewRecorder().Result(), nil
	})}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	recorder, err := tracing.New(config.Tracing{
		CaptureContent:   true,
		Outputs:          []string{"local", "langfuse"},
		CaptureRawBodies: true,
		Endpoint:         "https://trace.invalid/api/public/otel/v1/traces",
		PublicKey:        "fixture-public",
		SecretKey:        "fixture-secret",
	}, t.TempDir(), nil, exporter)
	require.NoError(t, err)
	closeRecorder := sync.OnceFunc(recorder.Close)
	t.Cleanup(closeRecorder)
	p, err := g.NewModel("gemini-3-pro", "")
	require.NoError(t, err)
	ctx, turn := tracing.StartTurn(recorder.Context(t.Context()), "chat", "fixture-gemini-turn")
	reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
	turn.End(err)
	require.NoError(t, err)
	assert.Equal(t, "final reply", reply)
	closeRecorder()

	paths, err := filepath.Glob(filepath.Join(temp, "flashclaw-traces", "*", "*", "fixture-gemini-turn."+tracing.TurnTraceID(ctx)+".jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	body, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	assert.NotContains(t, string(body), geminiFixtureKey)
	assert.NotContains(t, string(body), "RklOQUw=")
	lines := bytes.Split(bytes.TrimSuffix(body, []byte("\n")), []byte("\n"))
	require.Len(t, lines, 3)
	var generation map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(lines[1], &generation))
	assert.JSONEq(t, `{"prompt_token_count":12,"candidates_token_count":2,"thoughts_token_count":3,"total":17}`, string(generation["usage"]))
	for _, key := range []string{"input", "output", "raw_request_gzip_base64", "raw_response_gzip_base64"} {
		assert.NotContains(t, generation, key)
	}
	assert.Equal(t, `"gemini_opaque_state"`, string(generation["input_loss"]))
	assert.Equal(t, `"gemini_opaque_state"`, string(generation["output_loss"]))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, generations, 1)
	fields := generations[0]
	assert.Equal(t, "google-gemini", fields["langfuse.observation.metadata.backend"])
	assert.JSONEq(t, `{"prompt_token_count":12,"candidates_token_count":2,"thoughts_token_count":3,"total":17}`,
		fields["langfuse.observation.usage_details"])
	assert.Empty(t, fields["langfuse.observation.metadata.raw_request_gzip_base64"])
	assert.Empty(t, fields["langfuse.observation.metadata.raw_response_gzip_base64"])
}

func TestGeminiVisualChatIgnoresLocalTokenEstimate(t *testing.T) {
	calls := 0
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		calls++
		return copilotFixtureResponse(http.StatusOK, "text/event-stream", "data: "+geminiFixtureReply+"\n\n"), nil
	})
	p, err := g.NewModel("gemini-2.5-flash", "")
	require.NoError(t, err)
	p.WithImageRequestBudget(ImageRequestBudget{ChatTokenBudget: 400_000})
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewGray(image.Rect(0, 0, 8, 8))))
	ctx, ids := storetest.ModelImage(t, t.Context(), &pixels)
	p.textCounter = func(string) (int64, bool) { return 400_001, true }
	_, err = p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture photo", ImageIDs: ids}})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

func TestGeminiAliasReportsReturnedThoughtWithoutRequestingIt(t *testing.T) {
	var requestBody string
	g := geminiFixtureTransport(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		requestBody = string(raw)
		assert.Equal(t, "/v1beta/models/gemini-flash-latest:streamGenerateContent", r.URL.Path)
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Public thought from alias","thought":true},{"text":"final reply"}]},"finishReason":"STOP"}]}`+"\n\n")
		return w.Result(), nil
	})
	p, err := g.NewModel("gemini-flash-latest", "fixture instructions")
	require.NoError(t, err)

	var progress []string
	ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) { progress = append(progress, text) })
	reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture question"}})
	require.NoError(t, err)
	assert.Equal(t, "final reply", reply)

	// The alias is outside the known thinking families, so the client must not
	// proactively request thoughts; a thought the provider still returns is
	// protocol-marked public summary and is surfaced through the sink anyway.
	assert.False(t, geminiThoughtSummaries("gemini-flash-latest"))
	assert.NotContains(t, requestBody, "includeThoughts")
	assert.NotContains(t, requestBody, "thinkingConfig")
	assert.Equal(t, []string{"Public thought from alias"}, progress)
}

func TestGeminiStreamFailureFileLog(t *testing.T) {
	for _, tc := range []struct{ name, frame, kind, reason string }{
		{"valid provider error", `{"error":{"code":503,"message":"synthetic-marker"}}`, "error", "provider_error_frame"},
		{"malformed JSON", `{"synthetic-marker":`, "malformed", "malformed_frame"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			g := geminiFixtureTransport(t, func(*http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+tc.frame+"\n\n")
				return w.Result(), nil
			})
			provider, err := g.NewModel("gemini-3-flash", "")
			require.NoError(t, err)
			_, err = provider.Complete(servicelog.WithLogger(t.Context(), daily.Logger()), []conversation.Message{{Role: "user", Content: "fixture"}})
			require.ErrorIs(t, err, errGeminiStream)
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			log, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			assert.Contains(t, string(log), `"frame_type":"`+tc.kind+`"`)
			assert.Contains(t, string(log), `"reason":"`+tc.reason+`"`)
			assert.NotContains(t, string(log), "synthetic-marker")
		})
	}
}
