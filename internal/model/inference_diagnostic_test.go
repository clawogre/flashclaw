package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderInferenceFailureDiagnostic(t *testing.T) {
	const (
		secret      = "fixture-proxy-password@fixture.invalid"
		geminiData  = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"fixture\"}]}}]}\n\n"
		geminiFinal = "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"
	)
	for _, backend := range []struct {
		name, frame, failure, terminal string
	}{
		{name: "openai-compatible", frame: `{"choices":`},
		{name: copilotResponsesPath, frame: "data: {\"type\":\"response.created\"}\n\n", failure: "data: {\"type\":\"response.failed\"}\n\n", terminal: "response.failed"},
		{name: copilotMessagesPath, frame: "data: {\"type\":\"message_start\",\"message\":{\"role\":\"assistant\"}}\n\n", failure: "data: {\"type\":\"error\"}\n\n"},
		{name: "google-gemini", frame: geminiData, failure: "event: error\n\n"},
	} {
		t.Run(backend.name, func(t *testing.T) {
			stream := backend.failure != ""
			stage, media := InferenceBody, "application/json"
			if stream {
				stage, media = InferenceStream, "text/event-stream"
			}
			eofProblem := InferenceMalformed
			if stream {
				eofProblem = InferenceNoTerminal
			}
			type failureCase struct {
				name, wire, terminal string
				requestErr, readErr  error
				status               int
				stage                InferenceStage
				problem              InferenceProblem
			}
			tests := []failureCase{
				{name: "DNS before headers", requestErr: &net.DNSError{Name: secret}, stage: InferenceRequest, problem: InferenceDNS},
				{name: "deadline before headers", requestErr: context.DeadlineExceeded, stage: InferenceRequest, problem: InferenceTimeout},
				{name: "HTTP rejection", status: 502, stage: InferenceHTTP},
				{name: "empty", status: 200, stage: stage, problem: InferenceEmpty},
				{name: "deadline after data", wire: backend.frame, readErr: context.DeadlineExceeded, status: 200, stage: stage, problem: InferenceTimeout},
				{name: "I/O interrupted after data", wire: backend.frame, readErr: io.ErrUnexpectedEOF, status: 200, stage: stage, problem: InferenceReadInterrupted},
				{name: "EOF with invalid or incomplete response", wire: backend.frame, status: 200, stage: stage, problem: eofProblem},
			}
			if stream {
				tests = append(tests, failureCase{name: "explicit stream failure", wire: backend.failure, status: 200, stage: stage, problem: InferenceExplicitFailure, terminal: backend.terminal})
			}
			switch backend.name {
			case "google-gemini":
				tests = append(tests, failureCase{name: "deadline after finish reason", wire: geminiFinal, readErr: context.DeadlineExceeded, status: 200, stage: stage, problem: InferenceTimeout, terminal: "finishReason"})
			case copilotResponsesPath:
				wire := copilotSSE(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)
				tests = append(tests, failureCase{name: "completed without output", wire: wire, status: 200, stage: stage, problem: InferenceEmpty, terminal: "response.completed"})
			case copilotMessagesPath:
				wire := backend.frame + copilotSSE(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
				tests = append(tests, failureCase{name: "completed without output", wire: wire, status: 200, stage: stage, problem: InferenceEmpty, terminal: "message_stop"})
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					requests := 0
					client := http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						requests++
						if tc.requestErr != nil {
							return nil, fmt.Errorf("%s: %w", secret, tc.requestErr)
						}
						var body io.Reader = strings.NewReader(tc.wire)
						if tc.readErr != nil {
							body = io.MultiReader(body, iotest.ErrReader(fmt.Errorf("%s: %w", secret, tc.readErr)))
						}
						return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(body)}, nil
					})}
					var err error
					validate := func(openAIChoice) error { return errors.New("unexpected response accepted") }
					switch backend.name {
					case "openai-compatible":
						p, newErr := NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "", &client)
						require.NoError(t, newErr)
						_, err = p.chat(t.Context(), []byte("{}"), true, "model.complete", 0, false, validate)
					case "google-gemini":
						g, newErr := NewGemini("synthetic", &client)
						require.NoError(t, newErr)
						_, err = g.chat(t.Context(), []byte("{}"), "model.compaction", "fixture", 0, validate)
					default:
						p := &copilotInference{session: &CopilotSession{client: client}, origin: "https://api.githubcopilot.com", token: "synthetic", endpoint: backend.name}
						_, err = p.chat(t.Context(), []byte("{}"), "model.complete", "fixture", 0, false, validate)
					}
					require.Error(t, err)
					assert.Equal(t, 1, requests)
					assert.NotContains(t, err.Error(), secret)
					d, ok := InferenceFailureDiagnostic(err)
					require.True(t, ok)
					assert.Equal(t, tc.stage, d.Stage)
					assert.Equal(t, tc.status, d.Status)
					assert.Equal(t, tc.problem, d.Problem)
					assert.Equal(t, tc.wire != "", d.ReceivedBody)
					assert.Equal(t, tc.terminal, d.Terminal())
				})
			}
		})
	}
}

func TestCopilotStreamReadLimitDiagnostic(t *testing.T) {
	// Each CRLF comment occupies 1 KiB on the wire. Scanner strips CR, so
	// counting only the scanned lines cannot detect the extra byte.
	atLimit := strings.Repeat(":"+strings.Repeat("x", 1021)+"\r\n", 1<<14)
	for _, tc := range []struct {
		name, suffix string
		want         InferenceProblem
	}{
		{name: "EOF at the limit", want: InferenceNoTerminal},
		{name: "local cap cuts the stream", suffix: ":\r\n", want: InferenceReadLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := BeginInferenceDiagnostic()
			body := io.MultiReader(strings.NewReader(atLimit), strings.NewReader(tc.suffix))
			c := copilotInference{endpoint: copilotResponsesPath}
			_, err := c.readStream(body, nil, false, nil, d)
			require.ErrorIs(t, err, errCopilotStream)
			assert.Equal(t, tc.want, d.Problem)
		})
	}
}
