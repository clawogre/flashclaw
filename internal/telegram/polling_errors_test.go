package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/storage/sqlite/single/storetest"
)

type pollingTestTransport func(*http.Request) (*http.Response, error)

func (f pollingTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPollingFailureLog(t *testing.T) {
	const token = "100:synthetic-polling-token"
	const server = "https://telegram-polling.invalid"
	const privateText = "synthetic private poll response " + server + "/bot" + token
	for _, tc := range []struct {
		name, reason string
		status       int
		body         string
		transportErr error
	}{
		{name: "request deadline", reason: "timeout", transportErr: context.DeadlineExceeded},
		{name: "network timeout", reason: "timeout", transportErr: &net.DNSError{Err: privateText, IsTimeout: true}},
		{name: "wrapped network timeout", reason: "timeout", transportErr: fmt.Errorf("dial: %w", &net.DNSError{Err: privateText, IsTimeout: true})},
		{name: "joined network timeout", reason: "timeout", transportErr: errors.Join(errors.New(privateText), &net.DNSError{IsTimeout: true})},
		{name: "unauthorized", reason: "unauthorized", status: http.StatusUnauthorized},
		{name: "conflict", reason: "conflict", status: http.StatusConflict},
		{name: "rate limit", reason: "rate_limited", status: http.StatusTooManyRequests},
		{name: "unrecognized API error", reason: "unknown", status: http.StatusServiceUnavailable},
		{name: "malformed response", reason: "unknown", body: privateText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()

			polls := 0
			client := &http.Client{Transport: pollingTestTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				status, body := http.StatusOK, `{"ok":true,"result":true}`
				switch r.URL.Path {
				case "/bot" + token + "/getMe":
					body = `{"ok":true,"result":{"id":100,"is_bot":true,"username":"fixture"}}`
				case "/bot" + token + "/setMyCommands":
				case "/bot" + token + "/getUpdates":
					polls++
					if polls == 2 {
						cancel()
						return nil, context.Canceled
					}
					if tc.transportErr != nil {
						return nil, tc.transportErr
					}
					if tc.status != 0 {
						status = tc.status
						body = fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%q}`, status, privateText)
					} else {
						body = tc.body
					}
				default:
					return nil, fmt.Errorf("unexpected simulated Bot API request")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			core, observed := observer.New(zap.WarnLevel)
			dir := t.TempDir()
			_, channels := storetest.Open(t, dir)
			require.NoError(t, RunScoped(ctx, token, []int64{123}, 123, nil, channels, zap.New(core), dir, "",
				bot.WithServerURL(server), bot.WithHTTPClient(2*time.Second, client)))
			require.Equal(t, 2, polls, "poll requests = %d, want one failure and a retry before cancellation", polls)
			logs := observed.All()
			if len(logs) != 1 || logs[0].Message != "Telegram polling failed" {
				t.Fatalf("warnings = %+v, want exactly one polling warning", logs)
			}
			// The fixed category must be the only field, even when the SDK's
			// wrapped error contains the URL, token, or response payload.
			if fields := logs[0].ContextMap(); len(fields) != 1 || fields["reason"] != tc.reason {
				t.Fatalf("warning fields = %v, want only reason=%q", fields, tc.reason)
			}
		})
	}
}
