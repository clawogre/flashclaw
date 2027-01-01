package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

var circuitFixtureInput = []conversation.Message{{Role: "user", Content: "fixture input"}}

func failCircuitCalls(t *testing.T, circuit *InferenceCircuit, n int) {
	t.Helper()
	cause := errors.New("private fixture preparation failure")
	for range n {
		seq := circuit.Sequence()
		require.NoError(t, seq.Begin(t.Context()))
		require.ErrorIs(t, seq.Finish(t.Context(), cause), cause)
	}
}

func circuitFixtureOpenAI(t *testing.T, circuit *InferenceCircuit, roundTrip summaryTransport) *OpenAI {
	t.Helper()
	p, err := NewOpenAI("https://compatible.invalid", "fixture-model", "fixture-key", testPrompt, &http.Client{Transport: roundTrip})
	require.NoError(t, err)
	return p.WithInferenceCircuit(circuit)
}

func TestInferenceCircuitRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		core, logs := observer.New(zap.InfoLevel)
		circuit := NewInferenceCircuit(zap.New(core))
		failCircuitCalls(t, circuit, 6)
		pending := circuit.Sequence()
		require.NoError(t, pending.Begin(ctx))
		// The window uses return time. The first six failures expire here;
		// the pending attempt only starts contributing when it returns.
		time.Sleep(5 * time.Minute)
		_ = pending.Finish(ctx, errors.New("late preparation failure"))
		failCircuitCalls(t, circuit, 9)
		ok := circuit.Sequence()
		require.NoError(t, ok.Begin(ctx))
		require.NoError(t, ok.Finish(ctx, nil))
		old := circuit.Sequence()
		require.NoError(t, old.Begin(ctx))
		work, release, err := DispatchInference(old.Transport(ctx))
		require.NoError(t, err)
		defer release()
		openedAt := time.Now()
		failCircuitCalls(t, circuit, 1)
		refused := circuit.Sequence()
		err = refused.Begin(ctx)
		paused, okPaused := errors.AsType[*InferencePausedError](err)
		require.True(t, okPaused)
		assert.Equal(t, 11, paused.Failures)
		assert.Equal(t, openedAt.Add(30*time.Minute), paused.ResumeAt)

		// Opening does not revoke an already granted permit, and a late
		// failure from that permit must not count in the next generation.
		request, err := http.NewRequestWithContext(work, http.MethodPost, "https://fixture.invalid", nil)
		require.NoError(t, err)
		var sent int
		client := &http.Client{Transport: summaryTransport(func(*http.Request) (*http.Response, error) {
			sent++
			return nil, io.ErrUnexpectedEOF
		})}
		_, wireErr := DoInferenceHTTP(client, request)
		require.ErrorIs(t, wireErr, io.ErrUnexpectedEOF)
		assert.Equal(t, 1, sent)
		time.Sleep(30*time.Minute - time.Nanosecond)
		for range 20 {
			assert.ErrorContains(t, refused.Begin(ctx), paused.Error())
		}
		assert.Zero(t, logs.FilterMessage("LLM circuit resumed").Len())
		time.Sleep(time.Nanosecond)
		var callers sync.WaitGroup
		for range 8 {
			callers.Go(func() {
				seq := circuit.Sequence()
				assert.NoError(t, seq.Begin(ctx))
				_ = seq.Finish(ctx, nil)
			})
		}
		callers.Wait()
		synctest.Wait()
		require.Len(t, logs.FilterMessage("LLM circuit resumed").All(), 1)
		assert.ErrorIs(t, old.Finish(ctx, wireErr), io.ErrUnexpectedEOF)
		failCircuitCalls(t, circuit, 10)
		require.NoError(t, refused.Begin(ctx), "late failures and refusals must not enter the new window")
		_ = refused.Finish(ctx, errors.New("fresh failure 11"))
		require.ErrorContains(t, refused.Begin(ctx), "模型调用已暂停")
		opened := logs.FilterMessage("LLM circuit opened").All()
		require.Len(t, opened, 2)
		assert.Equal(t, "preparation", opened[0].ContextMap()["trigger_kind"])
		assert.NotContains(t, opened[0].ContextMap(), "error")

		// With no traffic the internal deadline still records recovery once.
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		require.Len(t, logs.FilterMessage("LLM circuit resumed").All(), 2)
		freshCore, freshLogs := observer.New(zap.InfoLevel)
		fresh := NewInferenceCircuit(zap.New(freshCore)).Sequence()
		require.NoError(t, fresh.Begin(ctx))
		assert.Len(t, freshLogs.FilterMessage("LLM circuit initialized").All(), 1)
		assert.Zero(t, freshLogs.FilterMessage("LLM circuit resumed").Len())
	})
}

func TestInferenceCircuitCancellationAndHandoff(t *testing.T) {
	circuit := NewInferenceCircuit(nil)
	ctx := t.Context()
	var requests, acknowledgements int
	var stop context.CancelFunc
	var cancelInTransport bool
	p := circuitFixtureOpenAI(t, circuit, func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		requests++
		if cancelInTransport {
			stop()
		}
		return nil, context.Canceled
	})
	failCircuitCalls(t, circuit, 8)
	before, cancel := context.WithCancel(ctx)
	cancel()
	_, err := p.Complete(before, circuitFixtureInput)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, requests)

	// This handoff succeeded locally, but cancellation before invoking the
	// HTTP client must not be counted as a dispatched failure.
	preSend, stop := context.WithCancel(ctx)
	seq := circuit.Sequence()
	require.NoError(t, seq.Begin(preSend))
	work, release, err := DispatchInference(seq.Transport(preSend))
	require.NoError(t, err)
	defer release()
	stop()
	req, err := http.NewRequestWithContext(work, http.MethodPost, "https://fixture.invalid", nil)
	require.NoError(t, err)
	_, err = DoInferenceHTTP(p.http, req)
	require.ErrorIs(t, seq.Finish(preSend, err), context.Canceled)
	assert.Zero(t, requests)

	during, stop := context.WithCancel(ctx)
	defer stop()
	cancelInTransport = true
	_, err = p.Complete(during, circuitFixtureInput)
	require.ErrorIs(t, err, context.Canceled)
	cancelInTransport = false
	_, err = p.Complete(ctx, circuitFixtureInput)
	require.Error(t, err, "transport cancellation with a live caller is a failure")
	assert.Equal(t, 2, requests)

	waiting := circuit.Sequence()
	require.NoError(t, waiting.Begin(ctx))
	failCircuitCalls(t, circuit, 1)
	withReceipt, receipts := conversation.WithPendingInputReceipts(ctx, func(context.Context, []int64) error {
		acknowledgements++
		return nil
	})
	receipts.Include(1)
	_, _, err = DispatchInference(waiting.Transport(conversation.InputTransport(withReceipt)))
	require.ErrorContains(t, err, "模型调用已暂停")
	assert.Zero(t, acknowledgements, "reject before committing the existing handoff")
	assert.Equal(t, 2, requests)
	require.ErrorIs(t, waiting.Finish(ctx, err), err)
}

func TestInferenceCircuitSharesProvidersAndOperations(t *testing.T) {
	ctx := t.Context()
	circuit := NewInferenceCircuit(nil)
	var compatible, gemini, control, copilot int
	p := circuitFixtureOpenAI(t, circuit, func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		compatible++
		if compatible == 3 {
			return copilotFixtureResponse(http.StatusOK, "application/json", finalOpenAIResponse), nil
		}
		return copilotFixtureResponse(http.StatusBadGateway, "text/plain", "complete provider error fixture"), nil
	})
	g, err := NewGemini("fixture-key", &http.Client{Transport: summaryTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		gemini++
		const frame = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial fixture\"}]}}]}\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(io.MultiReader(strings.NewReader(frame), iotest.ErrReader(context.DeadlineExceeded)))}, nil
	})})
	require.NoError(t, err)
	stream, err := g.NewModel("gemini-3-flash", testPrompt)
	require.NoError(t, err)
	stream.WithInferenceCircuit(circuit)
	session := NewCopilotSession(filepath.Join(t.TempDir(), "copilot"))
	require.NoError(t, session.saveToken(ctx, fixtureCopilotToken))
	session.client.Transport = copilotTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case copilotAccountURL:
			control++
			return copilotFixtureResponse(http.StatusOK, "application/json", fixtureCopilotAccount), nil
		case fixtureCopilotOrigin + "/models":
			control++
			return copilotFixtureResponse(http.StatusOK, "application/json", fixtureCopilotCatalog), nil
		case fixtureCopilotOrigin + copilotResponsesPath, fixtureCopilotOrigin + copilotMessagesPath:
			defer req.Body.Close()
			copilot++
			return copilotFixtureResponse(http.StatusServiceUnavailable, "text/plain", "opaque upstream fixture"), nil
		default:
			t.Error("unexpected provider request")
			return nil, errors.New("unexpected fixture request")
		}
	})
	for i := range 6 {
		_, err := p.Complete(ctx, circuitFixtureInput)
		if i == 2 {
			require.NoError(t, err)
		} else {
			original, state := ProviderOriginal(err)
			require.Equal(t, ProviderOriginalComplete, state)
			assert.Equal(t, "complete provider error fixture", original)
		}
	}
	for range 4 {
		_, err := stream.Summarize(ctx, "fixture transcript")
		d, ok := InferenceFailureDiagnostic(err)
		require.True(t, ok)
		assert.Equal(t, InferenceTimeout, d.Problem)
		assert.True(t, d.ReceivedBody)
		assert.Equal(t, http.StatusOK, d.Status)
	}
	for _, name := range []string{"gpt-fixture", "claude-fixture"} {
		_, err := session.NewModel(name, testPrompt).WithInferenceCircuit(circuit).Complete(ctx, circuitFixtureInput)
		require.ErrorIs(t, err, copilotHTTPError(http.StatusServiceUnavailable))
	}
	_, err = stream.SummarizeDailyMemory(ctx, "day fixture", nil)
	require.ErrorContains(t, err, "5 分钟内累计失败 11 次")
	_, err = session.NewModel("gpt-fixture", testPrompt).WithInferenceCircuit(circuit).Complete(ctx, circuitFixtureInput)
	require.ErrorContains(t, err, "预计北京时间")
	assert.Equal(t, 6, compatible)
	assert.Equal(t, 4, gemini)
	assert.Equal(t, 2, copilot)
	assert.Equal(t, 4, control, "refused calls do not even start credential/catalog preparation")
	_, err = session.DiscoverModels(ctx)
	require.NoError(t, err, "standalone non-inference operations are not gated")
	assert.Equal(t, 6, control)
}

func TestInferenceCircuitRetryPreservesTheProviderError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		prior, wire int
		wait        time.Duration
		tripInPrep  bool
		tripInWait  bool
	}{
		{name: "first rejection trips", prior: 10, wire: 1},
		{name: "second rejection trips", prior: 9, wire: 2, wait: time.Second},
		{name: "peer trips while waiting", prior: 9, wire: 1, wait: time.Second, tripInWait: true},
		{name: "peer trips while building retry", prior: 9, wire: 1, wait: time.Second, tripInPrep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				circuit := NewInferenceCircuit(nil)
				failCircuitCalls(t, circuit, tc.prior)
				var requests, prepare int
				ctx := conversation.WithUserInputFollowUpSource(t.Context(), func() ([]conversation.UserInput, error) {
					prepare++
					if tc.tripInPrep && prepare == 2 {
						failCircuitCalls(t, circuit, 1)
					}
					return nil, nil
				})
				var peerDone chan struct{}
				if tc.tripInWait {
					peerDone = make(chan struct{})
					time.AfterFunc(500*time.Millisecond, func() {
						defer close(peerDone)
						seq := circuit.Sequence()
						assert.NoError(t, seq.Begin(ctx))
						_ = seq.Finish(ctx, errors.New("peer failure"))
					})
				}
				p := circuitFixtureOpenAI(t, circuit, func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					requests++
					original := []string{"first 429 fixture", "second 429 fixture"}[min(requests-1, 1)]
					resp := copilotFixtureResponse(http.StatusTooManyRequests, "text/plain", original)
					resp.Header.Set("Retry-After", "1")
					return resp, nil
				})
				start := time.Now()
				_, err := p.Complete(ctx, circuitFixtureInput)
				assert.Equal(t, tc.wait, time.Since(start))
				if peerDone != nil {
					<-peerDone
				}
				original, state := ProviderOriginal(err)
				require.Equal(t, ProviderOriginalComplete, state)
				assert.Equal(t, []string{"first 429 fixture", "second 429 fixture"}[tc.wire-1], original)
				d, ok := InferenceFailureDiagnostic(err)
				require.True(t, ok)
				assert.Equal(t, http.StatusTooManyRequests, d.Status)
				_, err = p.Complete(ctx, circuitFixtureInput)
				require.ErrorContains(t, err, "模型调用已暂停")
				assert.Equal(t, tc.wire, requests)
			})
		})
	}
}

func TestInferenceCircuitNestedCompaction(t *testing.T) {
	for _, tc := range []struct {
		name           string
		prior          int
		prefixRecovery bool
	}{
		{name: "batch fallback still allowed", prior: 9},
		{name: "batch fallback cannot send after trip", prior: 10},
		{name: "outer preparation propagates without recounting", prior: 9, prefixRecovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			circuit := NewInferenceCircuit(nil)
			failCircuitCalls(t, circuit, tc.prior)
			_, channels := storetest.Open(t, t.TempDir())
			key := conversation.Key{ChatID: 42}
			bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
			id, err := bound.History.BeginTurn(ctx, key, strings.Repeat("Fixture old words. ", 20))
			require.NoError(t, err)
			require.NoError(t, bound.History.FinishTurn(ctx, key, id, "old answer"))
			var requests int
			p := circuitFixtureOpenAI(t, circuit, func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				requests++
				if requests == 1 {
					return copilotFixtureResponse(http.StatusBadGateway, "text/plain", "summary failure fixture"), nil
				}
				return copilotFixtureResponse(http.StatusOK, "application/json", finalOpenAIResponse), nil
			})
			session := conversation.New(p, bound.History, key)
			var compactErr error
			if tc.prefixRecovery {
				_, claim, err := session.ReplyToTicker(ctx, func(context.Context, conversation.Key, int) (string, func(context.Context) (int64, error), error) {
					return "", nil, conversation.ErrTickerRequestRoom
				})
				assert.Zero(t, claim)
				compactErr = err
			} else {
				ctx, compact := conversation.WithBatchCompact(ctx, func(err error) { compactErr = err })
				compact()
				_, err = session.Reply(ctx, "fixture input")
			}
			require.ErrorIs(t, compactErr, conversation.ErrCompaction)
			original, state := ProviderOriginal(compactErr)
			assert.Equal(t, ProviderOriginalComplete, state)
			assert.Equal(t, "summary failure fixture", original)
			switch {
			case tc.prior == 10:
				require.ErrorContains(t, err, "模型调用已暂停")
				assert.Equal(t, 1, requests, "the existing fallback may prepare but must not send")
			case tc.prefixRecovery:
				assert.Equal(t, 1, requests)
				failCircuitCalls(t, circuit, 1)
			default:
				require.NoError(t, err)
				assert.Equal(t, 2, requests)
				failCircuitCalls(t, circuit, 1)
			}
			stateAfter, err := bound.History.LoadContext(t.Context(), key)
			require.NoError(t, err)
			assert.Zero(t, stateAfter.ThroughID)
			assert.Empty(t, stateAfter.Summary)
			before := requests
			_, err = session.Compact(t.Context())
			require.ErrorIs(t, err, conversation.ErrCompaction)
			require.ErrorContains(t, err, "模型调用已暂停")
			assert.Equal(t, before, requests)
		})
	}
}

func TestInferenceCircuitLeavesDeferredTimerUnclaimed(t *testing.T) {
	ctx := t.Context()
	circuit := NewInferenceCircuit(nil)
	failCircuitCalls(t, circuit, 10)
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: 43}
	bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	p := circuitFixtureOpenAI(t, circuit, func(*http.Request) (*http.Response, error) {
		t.Error("a refused timer reached the transport")
		return nil, errors.New("unexpected transport")
	})
	session := conversation.New(p, bound.History, key)
	_, id, err := session.ReplyToTicker(ctx, func(context.Context, conversation.Key, int) (string, func(context.Context) (int64, error), error) {
		return "", nil, nil
	})
	assert.Zero(t, id)
	require.ErrorIs(t, err, conversation.ErrTickerNoEvents)
	// A wake with no event did not consume failure 11. Trip while the next
	// timer is preparing, after its first admission check but before commit.
	var prepared, claimed bool
	_, id, err = session.ReplyToTicker(ctx, func(context.Context, conversation.Key, int) (string, func(context.Context) (int64, error), error) {
		prepared = true
		failCircuitCalls(t, circuit, 1)
		return "fixture timer event", func(context.Context) (int64, error) {
			claimed = true
			return 0, errors.New("unexpected claim")
		}, nil
	})
	require.ErrorContains(t, err, "模型调用已暂停")
	assert.True(t, prepared)
	assert.False(t, claimed)
	assert.Zero(t, id)
}

func TestInferenceCircuitDoesNotSuppressToolExecution(t *testing.T) {
	circuit := NewInferenceCircuit(nil)
	failCircuitCalls(t, circuit, 10)
	var requests int
	p := circuitFixtureOpenAI(t, circuit, func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		requests++
		// A peer trips the circuit while this admitted request is in flight,
		// before the returned tools go through wire preflight or execution.
		failCircuitCalls(t, circuit, 1)
		return copilotFixtureResponse(http.StatusOK, "application/json", fakeOpenAIBatch(fakeOpenAICall("call_1", `{"q":"fixture"}`))), nil
	})
	stub := new(openAIToolStub)
	p.tools = stub
	_, err := p.Complete(t.Context(), circuitFixtureInput)
	require.ErrorContains(t, err, "模型调用已暂停")
	assert.Equal(t, []string{`{"q":"fixture"}`}, stub.calls)
	assert.Equal(t, 1, requests, "the next tool continuation is a new inference attempt")
}

type circuitBodyReader func([]byte) (int, error)

func (read circuitBodyReader) Read(p []byte) (int, error) { return read(p) }

func TestInferenceCircuitCopilotCredentialRead(t *testing.T) {
	const catalog = fixtureCopilotOrigin + "/models"
	for _, tc := range []struct {
		name, endpoint string
		readErr        error
		cancel         bool
	}{
		{name: "cancel account read", endpoint: copilotAccountURL, readErr: context.Canceled, cancel: true},
		{name: "cancel catalog read", endpoint: catalog, readErr: context.Canceled, cancel: true},
		{name: "transport cancellation", endpoint: copilotAccountURL, readErr: context.Canceled},
		{name: "read timeout", endpoint: catalog, readErr: context.DeadlineExceeded},
		{name: "interrupted read", endpoint: catalog, readErr: io.ErrUnexpectedEOF},
		{name: "malformed JSON", endpoint: catalog, readErr: io.EOF},
		{name: "malformed JSON with independent cancellation", endpoint: copilotAccountURL, readErr: io.EOF, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			circuit := NewInferenceCircuit(nil)
			failCircuitCalls(t, circuit, 10)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var control, posts int
			badReadPending := true
			const private = "fixture-private-read-data"
			s := NewCopilotSession(filepath.Join(t.TempDir(), "state"))
			require.NoError(t, s.saveToken(t.Context(), fixtureCopilotToken))
			s.client.Transport = copilotTransport(func(req *http.Request) (*http.Response, error) {
				endpoint := req.URL.String()
				switch endpoint {
				case copilotAccountURL, catalog:
					control++
					if badReadPending && endpoint == tc.endpoint {
						badReadPending = false
						end := circuitBodyReader(func([]byte) (int, error) {
							if tc.cancel {
								cancel()
							}
							if tc.readErr == io.EOF {
								return 0, io.EOF
							}
							return 0, fmt.Errorf("%s: %w", private, tc.readErr)
						})
						body := io.MultiReader(strings.NewReader(`{"private":"`+private), end)
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
					}
					if endpoint == copilotAccountURL {
						return copilotFixtureResponse(http.StatusOK, "application/json", fixtureCopilotAccount), nil
					}
					return copilotFixtureResponse(http.StatusOK, "application/json", fixtureCopilotCatalog), nil
				case fixtureCopilotOrigin + copilotResponsesPath:
					defer req.Body.Close()
					posts++
					return copilotFixtureResponse(http.StatusOK, "text/event-stream", copilotSSE(copilotResponsesText(`"fixture answer"`))), nil
				default:
					t.Error("unexpected Copilot request")
					return nil, errors.New("unexpected fixture request")
				}
			})
			p := s.NewModel("gpt-fixture", testPrompt).WithInferenceCircuit(circuit)
			_, err := p.Complete(ctx, circuitFixtureInput)
			require.ErrorIs(t, err, ErrCopilotCatalog)
			assert.NotContains(t, err.Error(), private)
			assert.Zero(t, posts)
			before := control
			if tc.cancel && tc.readErr == context.Canceled {
				require.ErrorIs(t, err, context.Canceled)
				got, err := p.Complete(t.Context(), circuitFixtureInput)
				require.NoError(t, err)
				assert.Equal(t, "fixture answer", got)
				assert.Equal(t, before+2, control)
				assert.Equal(t, 1, posts)
			} else {
				assert.NotErrorIs(t, err, context.Canceled)
				assert.ErrorContains(t, err, "invalid GitHub Copilot JSON response")
				_, err := p.Complete(t.Context(), circuitFixtureInput)
				require.ErrorContains(t, err, "模型调用已暂停")
				assert.Equal(t, before, control, "a refusal must not start credential or catalog reads")
				assert.Zero(t, posts)
			}
		})
	}
}
