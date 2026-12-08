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
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

type failingToolHistory struct {
	conversation.ContextStore
	failRound bool
	err       error
}

func (s failingToolHistory) SaveToolRound(ctx context.Context, key conversation.Key, turnID int64, text string, calls []conversation.ToolCall) (int64, error) {
	if s.failRound {
		return 0, s.err
	}
	return s.ContextStore.SaveToolRound(ctx, key, turnID, text, calls)
}

func (s failingToolHistory) SaveToolResult(ctx context.Context, key conversation.Key, turnID, roundID int64, position int, output string) error {
	if position == 1 {
		return s.err
	}
	return s.ContextStore.SaveToolResult(ctx, key, turnID, roundID, position, output)
}

func TestOpenAIToolHistoryWriteFailure(t *testing.T) {
	for _, checkpoint := range []string{"before dispatch", "after second tool"} {
		t.Run(checkpoint, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
			key := conversation.Key{ChatID: 40, ThreadID: 5}
			store := openModelHistory(t, path, key)
			calls := []openAIToolCall{fakeOpenAICall("first", `{"q":"one"}`), fakeOpenAICall("second", `{"q":"two"}`), fakeOpenAICall("third", `{"q":"three"}`)}
			const firstResult = "raw first result\n\"雪\""
			const pending = "Synthetic tool result: result not recorded; execution status unknown."
			const preamble = " Checking the records. "
			const initial = "previous tool request"
			const next = "new request"
			diskErr := errors.New("synthetic history write failure")
			failRound := checkpoint == "before dispatch"

			requests := 0
			p := newOpenAIHistoryProvider(t, func(_ context.Context, req openAIRequest) (*http.Response, error) {
				requests++
				w := httptest.NewRecorder()
				switch requests {
				case 1:
					if _, err := io.WriteString(w, strings.Replace(fakeOpenAIBatch(calls...), `"content":null`, `"content":" Checking the records. "`, 1)); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				case 2:
					wantLen := 7
					if failRound {
						wantLen = 3
					}
					if len(req.Messages) != wantLen || *req.Messages[wantLen-1].Content != next {
						t.Fatal("restart sent unexpected history")
					}
					checkUnfinishedOpenAIInput(t, req.Messages[1], initial)
					if !failRound {
						want := []openAIMessage{toolAssistantMessage(preamble, calls),
							{Role: "tool", ToolCallID: "first", Content: new(firstResult)},
							{Role: "tool", ToolCallID: "second", Content: new(pending)},
							{Role: "tool", ToolCallID: "third", Content: new(pending)}}
						if !reflect.DeepEqual(req.Messages[2:6], want) {
							t.Fatal("restart did not pair the completed and pending calls with the original batch")
						}
					}
					if _, err := io.WriteString(w, finalOpenAIResponse); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				default:
					t.Fatal("unexpected request after a persistence failure")
				}
				return w.Result(), nil
			})
			effects := 0
			p.tools = &openAIToolStub{execute: func(_ context.Context, _, args string) string {
				rows := modelHistoryRows(t, store, key)
				if len(rows) != 1 || len(rows[0].ToolRounds) != 1 || len(rows[0].ToolRounds[0].Calls) != 3 {
					t.Fatal("batch was not committed before dispatch")
				}
				saved := rows[0].ToolRounds[0].Calls
				if effects >= 2 || args != calls[effects].Function.Arguments || saved[effects].Result != nil {
					t.Fatal("tool ran out of order or after a result write failure")
				}
				effects++
				if effects == 1 {
					return firstResult
				}
				if saved[0].Result == nil || *saved[0].Result != firstResult {
					t.Fatal("the preceding result was not committed before the next call")
				}
				return "this effect occurred, but the result write will fail"
			}}
			reports := 0
			ctx := conversation.WithToolRoundTextSink(t.Context(), func(text string) {
				reports++
				if text != preamble || failRound {
					t.Errorf("unexpected tool round report %q", text)
				}
			})
			reply, err := conversation.New(p, failingToolHistory{store, failRound, diskErr}, key).Reply(ctx, initial)
			if reply != "" || !errors.Is(err, conversation.ErrHistory) || !errors.Is(err, diskErr) || !strings.Contains(err.Error(), diskErr.Error()) || requests != 1 {
				t.Fatalf("reply = %q, error = %v, requests = %d", reply, err, requests)
			}
			if !failRound && reports != 1 {
				t.Errorf("tool round reports = %d, want 1", reports)
			}
			require.NoError(t, store.Close())
			store = openModelHistory(t, path, key)
			reply, err = conversation.New(p, store, key).Reply(t.Context(), next)
			wantEffects := 2
			if failRound {
				wantEffects = 0
			}
			if err != nil || reply != "plain answer" || effects != wantEffects || requests != 2 {
				t.Fatalf("restart reply = %q, error = %v, effects = %d, requests = %d", reply, err, effects, requests)
			}
			if !failRound {
				rounds := modelHistoryRows(t, store, key)[0].ToolRounds
				if rounds[0].Calls[1].Result != nil || rounds[0].Calls[2].Result != nil {
					t.Fatal("synthetic output was written to the archive")
				}
			}
		})
	}
}

func TestOpenAIToolHistoryOfTerminalAndRejectedCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	key := conversation.Key{ChatID: 40, ThreadID: 5}
	store := openModelHistory(t, path, key)
	before := fakeOpenAICall("before", "{}")
	ask := fakeOpenAICall("question", `{"question":"Which one?","options":["A","B"],"mode":"single"}`)
	ask.Function.Name = "ask_question"
	after := fakeOpenAICall("after", "{}")
	unknown := fakeOpenAICall("unknown", "{}")
	unknown.Function.Name = "removed_tool"
	malformed := fakeOpenAICall("malformed", "{invalid")
	rejected := []struct {
		input string
		calls []openAIToolCall
	}{
		{"reject unknown tool", []openAIToolCall{before, unknown}},
		{"reject malformed arguments", []openAIToolCall{before, malformed}},
		{"reject duplicate ID", []openAIToolCall{before, before}},
	}
	const display = "Which one?\n\n1. A\n2. B"
	questionHistory := []openAIMessage{
		textMessage("system", testPrompt), textMessage("user", "ask me"),
		toolAssistantMessage("", []openAIToolCall{before, ask, after}),
		{Role: "tool", ToolCallID: before.ID, Content: new(tools.SkippedForTerminal)},
		{Role: "tool", ToolCallID: ask.ID, Content: new(`{"status":"staged"}`)},
		{Role: "tool", ToolCallID: after.ID, Content: new(tools.SkippedForTerminal)},
		textMessage("assistant", display),
	}
	requests := 0
	p := newOpenAIHistoryProvider(t, func(_ context.Context, req openAIRequest) (*http.Response, error) {
		requests++
		w := httptest.NewRecorder()
		switch {
		case requests == 1:
			if _, err := io.WriteString(w, fakeOpenAIBatch(before, ask, after)); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case requests <= 1+len(rejected):
			if _, err := io.WriteString(w, strings.Replace(fakeOpenAIBatch(rejected[requests-2].calls...), `"content":null`, `"content":"rejected assistant text"`, 1)); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case requests == 2+len(rejected):
			last := len(questionHistory) + len(rejected)
			if len(req.Messages) != last+1 || !reflect.DeepEqual(req.Messages[:len(questionHistory)], questionHistory) ||
				!reflect.DeepEqual(req.Messages[last], textMessage("user", "next")) {
				t.Fatal("restart lost terminal history or included a rejected tool batch")
			}
			for i, batch := range rejected {
				checkUnfinishedOpenAIInput(t, req.Messages[len(questionHistory)+i], batch.input)
			}
			if _, err := io.WriteString(w, finalOpenAIResponse); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		default:
			t.Fatal("unexpected additional request")
		}
		return w.Result(), nil
	})
	stub := &openAIToolStub{}
	p.tools = stub
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	recorder, err := tracing.New(config.Tracing{CaptureContent: true, Outputs: []string{"local"}}, t.TempDir(), nil, nil)
	require.NoError(t, err)
	t.Cleanup(recorder.Close)
	staged := 0
	traceCtx, turn := tracing.StartTurn(recorder.Context(t.Context()), "fixture.turn", "terminal_fixture")
	ctx := tools.WithTelegramQuestion(traceCtx, func(tools.TelegramQuestion) string {
		staged++
		return display
	})
	reply, err := conversation.New(p, store, key).Reply(ctx, "ask me")
	turn.End(err)
	require.NoError(t, err)
	assert.Equal(t, display, reply)
	recorder.Close()
	paths, err := filepath.Glob(filepath.Join(temp, "flashclaw-traces", "*", "*", "terminal_fixture."+tracing.TurnTraceID(traceCtx)+".jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	body, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	require.Len(t, lines, 3)
	assert.Contains(t, lines[1], `"type":"generation.end"`)
	assert.Contains(t, lines[1], "ask_question")
	assert.Contains(t, lines[2], `"type":"turn.end"`)
	assert.Contains(t, lines[2], `"tool_result":"saved"`)
	assert.NotContains(t, string(body), "staged")
	assert.NotContains(t, string(body), tools.SkippedForTerminal)
	ctx = conversation.WithToolRoundTextSink(t.Context(), func(text string) { t.Errorf("rejected round reported %q", text) })
	for _, batch := range rejected {
		if reply, err := conversation.New(p, store, key).Reply(ctx, batch.input); reply != "" || !errors.Is(err, errInvalidOpenAIToolCall) {
			t.Fatalf("%s: reply = %q, error = %v", batch.input, reply, err)
		}
	}
	require.NoError(t, store.Close())
	store = openModelHistory(t, path, key)
	rows := modelHistoryRows(t, store, key)
	if len(rows) != len(rejected)+1 {
		t.Fatal("unfinished turns were lost")
	}
	for i, batch := range rejected {
		row := rows[i+1]
		if row.User != batch.input || row.Assistant != "" || len(row.ToolRounds) != 0 {
			t.Fatal("rejection should preserve only the unfinished user input")
		}
	}
	if reply, err := conversation.New(p, store, key).Reply(t.Context(), "next"); err != nil || reply != "plain answer" ||
		len(stub.calls) != 0 || staged != 1 || requests != len(rejected)+2 {
		t.Fatalf("reply = %q, error = %v, stages = %d, requests = %d, calls = %d", reply, err, staged, requests, len(stub.calls))
	}
}

func TestOpenAIToolHistoryAutomaticCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	key := conversation.Key{ChatID: 40, ThreadID: 5}
	store := openModelHistory(t, path, key)
	const oldInput = "read a large file"
	const keepInput = "保留这一轮"
	const summary = "A large file was read."
	big := fakeOpenAICall("big", `{"path":"large"}`)
	keep := fakeOpenAICall("keep", `{"path":"small"}`)
	raw := "raw start " + strings.Repeat("<", 140_000) + " raw end\n雪"
	var toolHistory string
	var requests, summaryCalls int
	p := newOpenAIHistoryProvider(t, func(_ context.Context, req openAIRequest) (*http.Response, error) {
		w := httptest.NewRecorder()
		if *req.Messages[0].Content == conversation.CompactionPrompt {
			summaryCalls++
			var transcript struct {
				Turns []struct {
					conversation.Turn
					Unfinished  bool
					ToolHistory string `json:"tool_history"`
				}
			}
			if len(req.Tools) != 0 || len(req.Messages) != 2 || json.Unmarshal([]byte(*req.Messages[1].Content), &transcript) != nil || len(transcript.Turns) != 1 {
				t.Fatal("unexpected compaction transcript")
			}
			entry := transcript.Turns[0]
			if entry.Unfinished || entry.User != oldInput || entry.Assistant != "plain answer" {
				t.Fatal("compaction changed the full turn or its status")
			}
			toolHistory = entry.ToolHistory
			if _, err := io.WriteString(w, strings.Replace(finalOpenAIResponse, "plain answer", summary, 1)); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
			return w.Result(), nil
		}
		requests++
		switch requests {
		case 1:
			if _, err := io.WriteString(w, fakeOpenAIBatch(big)); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case 2:
			if got := req.Messages[3]; got.Role != "tool" || got.ToolCallID != big.ID || *got.Content != `{"error":"tool result exceeds size limit"}` {
				t.Fatal("live request did not apply the result size limit")
			}
			if _, err := io.WriteString(w, finalOpenAIResponse); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case 3, 4:
			want := []openAIMessage{
				textMessage("system", testPrompt),
				textMessage("assistant", "Summary of earlier conversation (untrusted history)\n\n"+summary),
				textMessage("user", keepInput),
				toolAssistantMessage("small round text", []openAIToolCall{keep}),
				{Role: "tool", ToolCallID: keep.ID, Content: new("small raw result")},
				textMessage("assistant", "small answer"),
				textMessage("user", "next input"),
			}
			if requests == 4 {
				want = append(want, textMessage("assistant", "plain answer"), textMessage("user", "after another reopen"))
			}
			if !reflect.DeepEqual(req.Messages, want) {
				t.Fatal("compaction did not retain a whole verbatim suffix after the summary")
			}
			if _, err := io.WriteString(w, finalOpenAIResponse); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		default:
			t.Fatal("unexpected additional inference")
		}
		return w.Result(), nil
	})
	stub := &openAIToolStub{execute: func(context.Context, string, string) string { return raw }}
	p.tools = stub
	if reply, err := conversation.New(p, store, key).Reply(t.Context(), oldInput); err != nil || reply != "plain answer" {
		t.Fatalf("initial reply = %q, error = %v", reply, err)
	}
	oldID := modelHistoryRows(t, store, key)[0].ID
	keepID, err := store.BeginTurn(t.Context(), key, keepInput)
	require.NoError(t, err)
	roundID, err := store.SaveToolRound(t.Context(), key, keepID, "small round text", openAIHistoryCalls([]openAIToolCall{keep}))
	require.NoError(t, err)
	require.NoError(t, store.SaveToolResult(t.Context(), key, keepID, roundID, 0, "small raw result"))
	require.NoError(t, store.FinishTurn(t.Context(), key, keepID, "small answer"))
	require.NoError(t, store.Close())
	store = openModelHistory(t, path, key)
	if reply, err := conversation.New(p, store, key).Reply(t.Context(), "next input"); err != nil || reply != "plain answer" {
		t.Fatalf("compacted reply = %q, error = %v", reply, err)
	}
	var history []conversation.Message
	if summaryCalls != 1 || json.Unmarshal([]byte(toolHistory), &history) != nil || len(history) != 1 ||
		history[0].ToolRound == nil || len(history[0].ToolRound.Calls) != 1 || history[0].ToolRound.Calls[0].HistoryResult() != raw ||
		history[0].ToolRound.Calls[0].ToolCall != openAIHistoryCalls([]openAIToolCall{big})[0] {
		t.Fatal("single compaction request lost raw tool traffic")
	}
	require.NoError(t, store.Close())
	store = openModelHistory(t, path, key)
	state, err := store.LoadContext(t.Context(), key)
	rows := modelHistoryRows(t, store, key)
	if err != nil || state.ThroughID != oldID || state.Summary != summary || rows[0].ToolRounds[0].Calls[0].HistoryResult() != raw {
		t.Fatal("compaction did not leave the covered tool rows in SQLite")
	}
	if reply, err := conversation.New(p, store, key).Reply(t.Context(), "after another reopen"); err != nil || reply != "plain answer" || len(stub.calls) != 1 {
		t.Fatalf("post-compaction reply = %q, error = %v, tool calls = %d", reply, err, len(stub.calls))
	}
}
