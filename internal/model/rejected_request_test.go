package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestRetryOnlyRejectedHTTPRound(t *testing.T) {
	base := errors.New("request failed")
	resp := &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"0"}}}
	rejected := MarkHTTPRejection(resp, base)
	var used bool
	assert.True(t, RetryRejected(t.Context(), rejected, &used))
	assert.False(t, RetryRejected(t.Context(), rejected, &used))
	assert.False(t, RetryRejected(t.Context(), nil, &used))
	assert.False(t, RetryRejected(t.Context(), base, &used))
	for _, code := range []int{200, 408, 500, 502, 503} {
		resp.StatusCode = code
		assert.False(t, RetryRejected(t.Context(), MarkHTTPRejection(resp, base), &used))
	}
	resp.StatusCode = 429
	resp.Header.Set("Retry-After", "7200")
	assert.False(t, RetryRejected(t.Context(), MarkHTTPRejection(resp, base), &used))
	c, stop := context.WithCancel(t.Context())
	stop()
	assert.False(t, RetryRejected(c, rejected, &used))
}

func TestRateLimitedRoundRegroupsWithoutRepeatingInput(t *testing.T) {
	pending := make(chan string, 1)
	var requests atomic.Int32
	svc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		want := []openAIMessage{textMessage("system", testPrompt), textMessage("user", "first")}
		if requests.Add(1) == 1 {
			assert.Equal(t, want, req.Messages)
			pending <- "second"
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		assert.Equal(t, append(want, textMessage("user", "second")), req.Messages)
		_, _ = io.WriteString(w, finalOpenAIResponse)
	}))
	defer svc.Close()
	p, err := NewOpenAI(svc.URL, "test-model", "test-key", testPrompt, svc.Client())
	require.NoError(t, err)
	ctx := conversation.WithFollowUpSource(t.Context(), func() ([]string, error) {
		select {
		case text := <-pending:
			return []string{text}, nil
		default:
			return nil, nil
		}
	})
	reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "first"}})
	require.NoError(t, err)
	assert.Equal(t, "plain answer", reply)
	assert.EqualValues(t, 2, requests.Load())
}
