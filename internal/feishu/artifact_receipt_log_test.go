package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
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
			_, publishErr := publishArtifact(ctx, client, logs.Logger().With(zap.String("source_message_id", "om_source")), chat, "fixture-attempt", kind, content)
			require.NoError(t, logs.Close())
			if tc.name == "success" {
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
				assert.NotContains(t, entries, "Feishu artifact publish response")
				assert.Contains(t, result["error"], "context deadline exceeded")
			}
		})
	}
}
