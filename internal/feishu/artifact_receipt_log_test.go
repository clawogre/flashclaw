package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestArtifactReceiptFileLog(t *testing.T) {
	const chat, kind, content = "oc_fixture", "file", `{"file_key":"file_fixture"}`
	receipt := func(id, chat, kind, content string) string {
		return fmt.Sprintf(`{ "code":0,"unknown":"kept","data":{"message_id":%q,"chat_id":%q,"msg_type":%q,"body":{"content":%q}}}`, id, chat, kind, content)
	}
	for _, tc := range []struct {
		name, raw, outcome, reason, mismatch, actual string
	}{
		{name: "success", raw: receipt("om_fixture", chat, kind, content), outcome: "receipt_valid"},
		{name: "timeout", outcome: "no_response"},
		{name: "missing", raw: `{"code":0}`, outcome: "unconfirmed", reason: "missing_receipt_data"},
		{name: "invalid_id", raw: receipt("invalid", chat, kind, content), outcome: "unconfirmed", reason: "invalid_message_id", mismatch: "message_id", actual: "invalid"},
		{name: "wrong_chat", raw: receipt("om_fixture", "oc_other", kind, content), outcome: "unconfirmed", reason: "chat_id_mismatch", mismatch: "chat_id", actual: "oc_other"},
		{name: "wrong_type", raw: receipt("om_fixture", chat, "image", content), outcome: "unconfirmed", reason: "msg_type_mismatch", mismatch: "msg_type", actual: "image"},
		{name: "rekeyed", raw: receipt("om_fixture", chat, kind, `{"file_key":"file_other","file_name":"fixture.pdf","file_size":123}`), outcome: "receipt_valid"},
		{name: "wrong_name", raw: receipt("om_fixture", chat, kind, `{"file_key":"file_other","file_name":"other.pdf"}`), outcome: "unconfirmed", reason: "artifact_filename_mismatch", mismatch: "file_name", actual: "other.pdf"},
		{name: "missing_key", raw: receipt("om_fixture", chat, kind, `{"file_name":"fixture.pdf"}`), outcome: "unconfirmed", reason: "artifact_key_mismatch", mismatch: "file_key"},
		{name: "wrong_key", raw: receipt("om_fixture", chat, kind, `{"file_key":"file_other"}`), outcome: "unconfirmed", reason: "artifact_key_mismatch", mismatch: "file_key", actual: "file_other"},
		{name: "malformed", raw: `{"code":0,"data":`, outcome: "invalid_response_json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			dir := filepath.Join(t.TempDir(), "log")
			logs, err := servicelog.Open(ctx, dir, zap.NewNop(), cancel)
			require.NoError(t, err)
			var wire []byte
			attempts := 0
			client := lark.NewClient("cli_receipt_fixture", "synthetic", lark.WithOpenBaseUrl("https://artifact.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(req *http.Request) (*http.Response, error) {
					body := `{"code":0,"tenant_access_token":"synthetic","expire":7200}`
					if req.URL.Path == "/open-apis/im/v1/messages" {
						attempts++
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						var err error
						wire, err = io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						body = tc.raw
						if tc.name == "timeout" {
							return nil, context.DeadlineExceeded
						}
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "X-Tt-Logid": {"receipt-fixture"}}, Body: io.NopCloser(bytes.NewBufferString(body))}, nil
				}))))
			_, publishErr := publishArtifact(ctx, client, logs.Logger().With(zap.String("source_message_id", "om_source")), chat, "fixture-attempt", kind, content, "fixture.pdf")
			require.NoError(t, logs.Close())
			if tc.outcome == "receipt_valid" {
				assert.NoError(t, publishErr)
			} else {
				assert.ErrorIs(t, publishErr, errArtifactUnconfirmed)
			}
			require.Equal(t, 1, attempts)
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			data, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			var request struct {
				UUID string `json:"uuid"`
			}
			require.NoError(t, json.Unmarshal(wire, &request))
			entries := make(map[string]map[string]any)
			dec := json.NewDecoder(bytes.NewReader(data))
			for {
				var entry map[string]any
				err := dec.Decode(&entry)
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				assert.Equal(t, "om_source", entry["source_message_id"])
				assert.Equal(t, request.UUID, entry["request_uuid"])
				entries[fmt.Sprint(entry["msg"])] = entry
			}
			assert.Equal(t, string(wire), entries["Feishu artifact publish request"]["request_json"])
			result := entries["Feishu artifact publish result"]
			assert.Equal(t, tc.outcome, result["outcome"])
			if tc.reason != "" {
				assert.Equal(t, tc.reason, result["reason"])
			}
			if tc.mismatch != "" {
				mismatch := entries["Feishu artifact receipt mismatch"]
				assert.Equal(t, tc.mismatch, mismatch["field"])
				assert.Equal(t, tc.actual, mismatch["actual"])
				if tc.mismatch == "message_id" {
					assert.Equal(t, messageID.String(), mismatch["expected_pattern"])
				} else {
					assert.NotEmpty(t, mismatch["expected"])
				}
			}
			if tc.raw != "" {
				response := entries["Feishu artifact publish response"]
				assert.Equal(t, tc.raw, response["response_body"])
				assert.Equal(t, float64(200), response["http_status"])
				assert.Equal(t, "receipt-fixture", response["platform_request_id"])
			} else {
				// A no-response transport failure is still logged per attempt, with
				// no status code or body, before the final summary.
				noResponse := entries["Feishu artifact publish response"]
				require.NotNil(t, noResponse)
				assert.Equal(t, "no_response", noResponse["outcome"])
				assert.Equal(t, float64(1), noResponse["http_attempt"])
				assert.NotContains(t, noResponse, "http_status")
				assert.NotContains(t, noResponse, "response_body")
				assert.Contains(t, noResponse["error"], "context deadline exceeded")
				assert.Contains(t, result["error"], "context deadline exceeded")
			}
		})
	}
}

type artifactTokenCache struct {
	mu     sync.Mutex
	fail   error
	values []string
	calls  int
	store  map[string]artifactCachedToken
}

type artifactCachedToken struct {
	value  string
	expire time.Time
}

func (c *artifactTokenCache) Get(_ context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail != nil {
		err := c.fail
		c.fail = nil
		return "", err
	}
	if c.calls < len(c.values) {
		value := c.values[c.calls]
		c.calls++
		if value != "" {
			return value, nil
		}
	} else {
		c.calls++
	}
	if c.store != nil {
		if cached, ok := c.store[key]; ok && cached.expire.After(time.Now()) {
			return cached.value, nil
		}
	}
	return "", nil
}

func (c *artifactTokenCache) Set(_ context.Context, key, value string, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		c.store = make(map[string]artifactCachedToken)
	}
	c.store[key] = artifactCachedToken{value: value, expire: time.Now().Add(ttl)}
	return nil
}

func readArtifactLogEntries(t *testing.T, dir string) []map[string]any {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var entries []map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var entry map[string]any
		err := dec.Decode(&entry)
		if err == io.EOF {
			return entries
		}
		require.NoError(t, err)
		entries = append(entries, entry)
	}
}

func artifactReceiptClient(t *testing.T, handler func(*http.Request) (*http.Response, error), cache larkcore.Cache) *lark.Client {
	t.Helper()
	options := []lark.ClientOptionFunc{
		lark.WithOpenBaseUrl("https://artifact.example.invalid"), lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(handler))),
	}
	if cache != nil {
		options = append(options, lark.WithTokenCache(cache))
		t.Cleanup(func() {
			// The pinned SDK stores the injected cache in package-global state.
			// Restore a working empty cache rather than leaving test failure mode active.
			lark.NewClient("cli_restore", "restore", lark.WithTokenCache(&artifactTokenCache{}))
		})
	}
	return lark.NewClient("cli_receipt_fixture", "synthetic", options...)
}

func TestArtifactReceiptDistinguishesTokenFailureAndMessageRetries(t *testing.T) {
	t.Run("token acquisition fails before message endpoint", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		logDir := filepath.Join(t.TempDir(), "log")
		logs, err := servicelog.Open(ctx, logDir, zap.NewNop(), cancel)
		require.NoError(t, err)
		var tokenCalls, messageCalls int
		client := artifactReceiptClient(t, func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				tokenCalls++
			case "/open-apis/im/v1/messages":
				messageCalls++
			}
			return nil, errors.New("unexpected HTTP call")
		}, &artifactTokenCache{fail: errors.New("synthetic token cache unavailable")})
		_, publishErr := publishArtifact(ctx, client, logs.Logger(), "oc_fixture", "token-failure", "file", `{"file_key":"fixture"}`, "fixture.pdf")
		require.ErrorIs(t, publishErr, errArtifactUnconfirmed)
		require.NoError(t, logs.Close())
		require.Zero(t, tokenCalls)
		require.Zero(t, messageCalls)
		var result map[string]any
		for _, entry := range readArtifactLogEntries(t, logDir) {
			if entry["msg"] == "Feishu artifact publish result" {
				result = entry
			}
		}
		require.NotNil(t, result)
		assert.Equal(t, float64(0), result["http_attempts"])
		assert.Equal(t, "not_attempted", result["outcome"])
		assert.Equal(t, "message_endpoint_not_called", result["reason"])
		assert.Contains(t, result["error"], "synthetic token cache unavailable")
	})

	t.Run("invalid token retries and second message times out", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		logDir := filepath.Join(t.TempDir(), "log")
		logs, err := servicelog.Open(ctx, logDir, zap.NewNop(), cancel)
		require.NoError(t, err)
		var tokenCalls, messageCalls int
		client := artifactReceiptClient(t, func(req *http.Request) (*http.Response, error) {
			header := http.Header{"Content-Type": {"application/json"}}
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				tokenCalls++
				body := `{"code":0,"tenant_access_token":"fresh-token","expire":7200}`
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			case "/open-apis/im/v1/messages":
				messageCalls++
				if messageCalls == 1 {
					header.Set("X-Tt-Logid", "first-message-id")
					body := `{"code":99991663,"msg":"synthetic tenant token invalid"}`
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				return nil, context.DeadlineExceeded
			default:
				return nil, errors.New("unexpected HTTP call")
			}
		}, &artifactTokenCache{values: []string{"stale-token", ""}})
		_, publishErr := publishArtifact(ctx, client, logs.Logger(), "oc_fixture", "token-retry", "file", `{"file_key":"fixture"}`, "fixture.pdf")
		require.ErrorIs(t, publishErr, errArtifactUnconfirmed)
		require.NoError(t, logs.Close())
		assert.Equal(t, 1, tokenCalls)
		assert.Equal(t, 2, messageCalls)
		entries := readArtifactLogEntries(t, logDir)
		var responses, results []map[string]any
		for _, entry := range entries {
			switch entry["msg"] {
			case "Feishu artifact publish response":
				responses = append(responses, entry)
			case "Feishu artifact publish result":
				results = append(results, entry)
			}
		}
		require.Len(t, responses, 2)
		require.Len(t, results, 1)
		assert.Equal(t, float64(1), responses[0]["http_attempt"])
		assert.Equal(t, float64(200), responses[0]["http_status"])
		assert.Equal(t, "first-message-id", responses[0]["platform_request_id"])
		assert.JSONEq(t, `{"code":99991663,"msg":"synthetic tenant token invalid"}`, responses[0]["response_body"].(string))
		// The second attempt failed before any response; its real error is logged
		// as its own no_response record instead of being visible only in the summary.
		assert.Equal(t, float64(2), responses[1]["http_attempt"])
		assert.Equal(t, "no_response", responses[1]["outcome"])
		assert.NotContains(t, responses[1], "http_status")
		assert.NotContains(t, responses[1], "platform_request_id")
		assert.Contains(t, responses[1]["error"], "context deadline exceeded")
		assert.Equal(t, float64(2), results[0]["http_attempts"])
		assert.Equal(t, float64(2), results[0]["http_attempt"])
		assert.Equal(t, float64(0), results[0]["http_status"])
		assert.Equal(t, "no_response", results[0]["outcome"])
		assert.Equal(t, "transport_error_before_response", results[0]["reason"])
		assert.Contains(t, results[0]["error"], "context deadline exceeded")
	})
}

func TestArtifactReceiptLogsGatewayTimeoutBody(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	logDir := filepath.Join(t.TempDir(), "log")
	logs, err := servicelog.Open(ctx, logDir, zap.NewNop(), cancel)
	require.NoError(t, err)
	var messageCalls int
	client := artifactReceiptClient(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			body := `{"code":0,"tenant_access_token":"synthetic","expire":7200}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		require.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
		messageCalls++
		body := `{"code":123456789,"msg":"synthetic gateway timeout"}`
		header := http.Header{"Content-Type": {"application/json"}, "X-Tt-Logid": {"gateway-timeout-id"}}
		return &http.Response{StatusCode: http.StatusGatewayTimeout, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	}, &artifactTokenCache{})
	_, publishErr := publishArtifact(ctx, client, logs.Logger(), "oc_fixture", "gateway-timeout", "file", `{"file_key":"fixture"}`, "fixture.pdf")
	require.ErrorIs(t, publishErr, errArtifactUnconfirmed)
	require.NoError(t, logs.Close())
	require.Equal(t, 1, messageCalls)
	var response, result map[string]any
	for _, entry := range readArtifactLogEntries(t, logDir) {
		switch entry["msg"] {
		case "Feishu artifact publish response":
			response = entry
		case "Feishu artifact publish result":
			result = entry
		}
	}
	require.NotNil(t, response)
	require.NotNil(t, result)
	assert.Equal(t, float64(504), response["http_status"])
	assert.Equal(t, "gateway-timeout-id", response["platform_request_id"])
	assert.JSONEq(t, `{"code":123456789,"msg":"synthetic gateway timeout"}`, response["response_body"].(string))
	assert.Equal(t, float64(504), result["http_status"])
	assert.Equal(t, "gateway-timeout-id", result["platform_request_id"])
	assert.Equal(t, float64(123456789), result["platform_code"])
	assert.Equal(t, "server_timeout", result["outcome"])
	assert.Equal(t, "http_504_gateway_timeout", result["reason"])
}

func TestArtifactReceiptLongValidBodyIsDeliveredAndLogTruncated(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	logDir := filepath.Join(t.TempDir(), "log")
	logs, err := servicelog.Open(ctx, logDir, zap.NewNop(), cancel)
	require.NoError(t, err)
	var messageCalls int
	// A legal success receipt whose unknown padding pushes the whole body past
	// the 32 KiB diagnostic cap. The SDK must still receive every byte.
	padding := strings.Repeat("x", 40*1024)
	receipt := fmt.Sprintf(
		`{"code":0,"msg":"ok","data":{"message_id":"om_long","chat_id":"oc_fixture","msg_type":"file","body":{"content":%q}},"padding":%q}`,
		`{"file_key":"file_fixture"}`, padding)
	client := artifactReceiptClient(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			body := `{"code":0,"tenant_access_token":"synthetic","expire_in":7200}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		require.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
		messageCalls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
			"Content-Type": {"application/json"}, "X-Tt-Logid": {"long-receipt-id"},
		}, Body: io.NopCloser(strings.NewReader(receipt))}, nil
	}, &artifactTokenCache{})
	received, publishErr := publishArtifact(ctx, client, logs.Logger(), "oc_fixture", "long-receipt", "file", `{"file_key":"file_fixture"}`, "fixture.pdf")
	require.NoError(t, publishErr)
	assert.Equal(t, `{"file_key":"file_fixture"}`, received)
	require.NoError(t, logs.Close())
	require.Equal(t, 1, messageCalls)

	var response, result map[string]any
	for _, entry := range readArtifactLogEntries(t, logDir) {
		switch entry["msg"] {
		case "Feishu artifact publish response":
			response = entry
		case "Feishu artifact publish result":
			result = entry
		}
	}
	require.NotNil(t, response)
	require.NotNil(t, result)
	// The full receipt parsed successfully, proving the SDK was not handed a
	// capped body; only the diagnostic prefix is bounded and marked truncated.
	assert.Equal(t, "receipt_valid", result["outcome"])
	assert.Equal(t, true, response["response_truncated"])
	assert.LessOrEqual(t, len(response["response_body"].(string)), maxMessageBody)
	assert.Equal(t, "long-receipt-id", response["platform_request_id"])
}

func TestArtifactReceiptLogsEachNoResponseAttemptBeforeRetrySuccess(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	logDir := filepath.Join(t.TempDir(), "log")
	logs, err := servicelog.Open(ctx, logDir, zap.NewNop(), cancel)
	require.NoError(t, err)
	dialErr := &net.OpError{Op: "dial", Net: "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 443},
		Err:  errors.New("synthetic connection refused")}
	var messageCalls int
	client := artifactReceiptClient(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			body := `{"code":0,"tenant_access_token":"synthetic","expire_in":7200}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		require.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
		messageCalls++
		if messageCalls == 1 {
			// A bare dial OpError is wrapped once by http.Client into *url.Error,
			// which the pinned SDK recognizes as DialFailedError and retries once.
			return nil, dialErr
		}
		body := `{"code":0,"msg":"ok","data":{"message_id":"om_retry","chat_id":"oc_fixture","msg_type":"file","body":{"content":"{\"file_key\":\"file_fixture\"}"}}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
			"Content-Type": {"application/json"}, "X-Tt-Logid": {"retry-success-id"},
		}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}, &artifactTokenCache{})
	received, publishErr := publishArtifact(ctx, client, logs.Logger(), "oc_fixture", "retry-delivery", "file", `{"file_key":"file_fixture"}`, "fixture.pdf")
	require.NoError(t, publishErr)
	assert.Equal(t, `{"file_key":"file_fixture"}`, received)
	require.NoError(t, logs.Close())
	assert.Equal(t, 2, messageCalls)

	var responses, results []map[string]any
	for _, entry := range readArtifactLogEntries(t, logDir) {
		switch entry["msg"] {
		case "Feishu artifact publish response":
			responses = append(responses, entry)
		case "Feishu artifact publish result":
			results = append(results, entry)
		}
	}
	require.Len(t, responses, 2)
	require.Len(t, results, 1)
	// The first dial failure is recorded on its own before the successful retry.
	assert.Equal(t, float64(1), responses[0]["http_attempt"])
	assert.Equal(t, "no_response", responses[0]["outcome"])
	assert.NotContains(t, responses[0], "http_status")
	assert.NotContains(t, responses[0], "platform_request_id")
	assert.NotContains(t, responses[0], "response_body")
	assert.Contains(t, responses[0]["error"], "synthetic connection refused")
	assert.Equal(t, float64(2), responses[1]["http_attempt"])
	assert.Equal(t, float64(200), responses[1]["http_status"])
	assert.Equal(t, "retry-success-id", responses[1]["platform_request_id"])
	assert.Equal(t, "receipt_valid", results[0]["outcome"])
}

func TestArtifactReceiptOmitsPlatformCodeWhen504BodyHasNoCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "code absent", body: `{"error":"upstream timeout"}`},
		{name: "code wrong type", body: `{"code":"not-a-number","error":"upstream timeout"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			logDir := filepath.Join(t.TempDir(), "log")
			logs, err := servicelog.Open(ctx, logDir, zap.NewNop(), cancel)
			require.NoError(t, err)
			client := artifactReceiptClient(t, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					body := `{"code":0,"tenant_access_token":"synthetic","expire_in":7200}`
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				return &http.Response{StatusCode: http.StatusGatewayTimeout, Header: http.Header{
					"Content-Type": {"application/json"}, "X-Tt-Logid": {"no-code-id"},
				}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}, &artifactTokenCache{})
			_, publishErr := publishArtifact(ctx, client, logs.Logger(), "oc_fixture", "no-code-504", "file", `{"file_key":"file_fixture"}`, "fixture.pdf")
			require.ErrorIs(t, publishErr, errArtifactUnconfirmed)
			require.NoError(t, logs.Close())

			var response, result map[string]any
			for _, entry := range readArtifactLogEntries(t, logDir) {
				switch entry["msg"] {
				case "Feishu artifact publish response":
					response = entry
				case "Feishu artifact publish result":
					result = entry
				}
			}
			require.NotNil(t, response)
			require.NotNil(t, result)
			assert.Equal(t, float64(504), response["http_status"])
			assert.Equal(t, "no-code-id", response["platform_request_id"])
			assert.Equal(t, tc.body, response["response_body"])
			assert.Equal(t, float64(504), result["http_status"])
			assert.Equal(t, "no-code-id", result["platform_request_id"])
			assert.NotContains(t, result, "platform_code")
			assert.Equal(t, "server_timeout", result["outcome"])
			assert.Equal(t, "http_504_gateway_timeout", result["reason"])
		})
	}
}
