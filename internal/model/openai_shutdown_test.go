package model

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestOpenAIShutdownBoundary(t *testing.T) {
	for _, stage := range []string{"final response", "tool proposal", "request timeout", "running tool"} {
		t.Run(stage, func(t *testing.T) {
			testCtx, endTest := context.WithTimeout(t.Context(), 5*time.Second)
			defer endTest()
			work, stop := context.WithCancelCause(testCtx)
			defer stop(nil)
			grace, expire := context.WithCancelCause(testCtx)
			defer expire(nil)
			ctx := conversation.WithShutdownGrace(work, grace)
			requestStarted, releaseResponse := make(chan struct{}), make(chan struct{})
			toolStarted := make(chan struct{})
			transportCause := make(chan error, 1)
			var requests atomic.Int32
			provider := newOpenAIHistoryProvider(t, func(ctx context.Context, _ openAIRequest) (*http.Response, error) {
				if requests.Add(1) != 1 {
					t.Error("unexpected provider continuation")
					return nil, context.Canceled
				}
				close(requestStarted)
				if stage == "request timeout" {
					<-ctx.Done()
					transportCause <- context.Cause(ctx)
					return nil, ctx.Err()
				}
				if stage != "running tool" {
					select {
					case <-releaseResponse:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				body := finalOpenAIResponse
				if stage == "tool proposal" || stage == "running tool" {
					body = fakeOpenAIBatch(fakeOpenAICall("synthetic_call", "{}"))
				}
				w := httptest.NewRecorder()
				_, err := io.Copy(w, strings.NewReader(body))
				return w.Result(), err
			})
			tool := &openAIToolStub{execute: func(ctx context.Context, _, _ string) string {
				if stage != "running tool" {
					t.Error("tool proposal was executed")
					return "unexpected"
				}
				close(toolStarted)
				<-ctx.Done()
				return "tool observed cancellation"
			}}
			provider.tools = tool
			history := openModelHistory(t, filepath.Join(t.TempDir(), "private", "shutdown.sqlite3"))
			key := conversation.Key{ChatID: 20, ThreadID: 5}
			type outcome struct {
				reply string
				err   error
			}
			done := make(chan outcome, 1)
			go func() {
				reply, err := conversation.New(provider, history, key).Reply(ctx, "original input")
				done <- outcome{reply, err}
			}()
			started := requestStarted
			if stage == "running tool" {
				started = toolStarted
			}
			select {
			case <-started:
			case <-testCtx.Done():
				t.Fatal("stage did not start")
			}
			stop(conversation.ErrShutdown)
			if stage == "request timeout" {
				expire(context.DeadlineExceeded)
			} else {
				close(releaseResponse)
			}
			var result outcome
			select {
			case result = <-done:
			case <-testCtx.Done():
				t.Fatal("turn did not stop")
			}
			rows := modelHistoryRows(t, history, key)
			require.Len(t, rows, 1)
			assert.Equal(t, int32(1), requests.Load())
			if stage == "final response" {
				require.NoError(t, result.err)
				assert.Equal(t, "plain answer", result.reply)
				assert.Equal(t, result.reply, rows[0].Assistant)
				assert.Empty(t, tool.calls)
				return
			}
			require.ErrorIs(t, result.err, conversation.ErrShutdown)
			assert.Empty(t, result.reply)
			assert.Empty(t, rows[0].Assistant)
			if stage == "running tool" {
				assert.NoError(t, grace.Err())
				require.Len(t, tool.calls, 1)
				require.Len(t, rows[0].ToolRounds, 1)
				require.Len(t, rows[0].ToolRounds[0].Calls, 1)
				require.NotNil(t, rows[0].ToolRounds[0].Calls[0].Result)
				assert.Equal(t, "tool observed cancellation", *rows[0].ToolRounds[0].Calls[0].Result)
			} else {
				assert.Empty(t, tool.calls)
				assert.Empty(t, rows[0].ToolRounds)
			}
			if stage == "request timeout" {
				require.Len(t, transportCause, 1)
				assert.ErrorIs(t, <-transportCause, context.Canceled)
			}
		})
	}
}
