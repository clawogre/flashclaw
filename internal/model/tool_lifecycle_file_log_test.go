package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

func TestToolLifecycleFileLogDistinguishesReturnedAndSaved(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx = servicelog.WithTurn(servicelog.WithLogger(ctx, daily.Logger()), "fixture-tool-turn")
	key := conversation.Key{ChatID: 40, ThreadID: 5}
	store := openModelHistory(t, filepath.Join(t.TempDir(), "history.sqlite3"), key)
	const output = "tool body not present in lifecycle rows"
	calls := []openAIToolCall{fakeOpenAICall("first", "{}"), fakeOpenAICall("second", "{}"), fakeOpenAICall("unexecuted", "{}")}
	p := newOpenAIHistoryProvider(t, func(context.Context, openAIRequest) (*http.Response, error) {
		w := httptest.NewRecorder()
		_, err := io.WriteString(w, fakeOpenAIBatch(calls...))
		return w.Result(), err
	})
	executed := 0
	p.tools = &openAIToolStub{execute: func(context.Context, string, string) string { executed++; return output }}
	failure := errors.New("fixture result write failure")
	_, err = conversation.New(p, failingToolHistory{ContextStore: store, err: failure}, key).Reply(ctx, "synthetic")
	require.ErrorIs(t, err, failure)
	assert.Equal(t, 2, executed)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	got := make(map[string][]string)
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			var row struct {
				Msg     string `json:"msg"`
				Turn    string `json:"turn_id"`
				Call    string `json:"tool_call_id"`
				Stage   string `json:"stage"`
				Outcome string `json:"outcome"`
				Err     string `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Msg != "tool call lifecycle" {
				continue
			}
			assert.Equal(t, "fixture-tool-turn", row.Turn)
			assert.NotContains(t, line, output)
			if row.Stage == "result_store" && row.Outcome == "failed" {
				assert.Equal(t, "second", row.Call)
				assert.Contains(t, row.Err, failure.Error())
			}
			got[row.Call] = append(got[row.Call], row.Stage+":"+row.Outcome)
		}
	}
	assert.Equal(t, map[string][]string{
		"first":      {"request:accepted", "round_store:saved", "execution:started", "execution:returned", "result_store:saved"},
		"second":     {"request:accepted", "round_store:saved", "execution:started", "execution:returned", "result_store:failed"},
		"unexecuted": {"request:accepted", "round_store:saved", "execution:skipped"},
	}, got)
}

func TestToolLifecycleFileLogSkipsRemainderAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx = servicelog.WithLogger(ctx, daily.Logger())
	key := conversation.Key{ChatID: 40, ThreadID: 5}
	store := openModelHistory(t, filepath.Join(t.TempDir(), "history.sqlite3"), key)
	p := newOpenAIHistoryProvider(t, func(context.Context, openAIRequest) (*http.Response, error) {
		w := httptest.NewRecorder()
		_, err := io.WriteString(w, fakeOpenAIBatch(fakeOpenAICall("first", "{}"), fakeOpenAICall("later", "{}")))
		return w.Result(), err
	})
	stub := &openAIToolStub{execute: func(context.Context, string, string) string { cancel(); return "first output" }}
	p.tools = stub
	_, err = conversation.New(p, store, key).Reply(ctx, "synthetic")
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, stub.calls, 1)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	got := make(map[string][]string)
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			stage, _ := row["stage"].(string)
			if row["msg"] != "tool call lifecycle" || (stage != "execution" && stage != "result_store") {
				continue
			}
			id, _ := row["tool_call_id"].(string)
			outcome, _ := row["outcome"].(string)
			got[id] = append(got[id], stage+":"+outcome)
			if id == "later" {
				assert.Equal(t, "context_ended", row["reason"])
			}
		}
	}
	assert.Equal(t, map[string][]string{
		"first": {"execution:started", "execution:returned", "result_store:saved"},
		"later": {"execution:skipped"},
	}, got)
}
