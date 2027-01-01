package turnprogress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/tools"
)

func TestPlanTurnErrorUTF16Boundary(t *testing.T) {
	const (
		heading           = "⚠️ FlashClaw 未完成本轮\n处理超时。"
		diagnosticHeading = "\n\n原始错误：\n"
		timestamp         = "2026-12-05T10:00:00+08:00"
		metadata          = "\n\n发生时间：" + timestamp + "\n排障编号：fixture · deadline_exceeded\nFlashClaw：vfixture"
	)
	// U+1F9EA occupies two UTF-16 units. The fixed text above is all BMP.
	diagnostic := strings.Repeat("a", MaxUTF16-len([]rune(heading+diagnosticHeading+metadata))-2) + "🧪"
	plan := func(diagnostic string) TurnErrorNotice {
		// Keep the independent byte guard above the UTF-16 boundary.
		return PlanTurnError("处理超时。", diagnostic, timestamp, "fixture", "deadline_exceeded", "vfixture", MaxUTF16*3, func(text string) bool {
			return UTF16Units(text) <= MaxUTF16
		})
	}
	inline := plan(diagnostic)
	require.Equal(t, heading+diagnosticHeading+diagnostic+metadata, inline.Text)
	require.Equal(t, MaxUTF16, UTF16Units(inline.Text))
	require.Empty(t, inline.Attachment)
	oversize := diagnostic + "a"
	file := plan(oversize)
	require.Equal(t, heading+metadata, file.Text)
	require.Equal(t, oversize, file.Attachment)
}

func TestPlanTurnErrorKeepsExactOriginal(t *testing.T) {
	const original = "  upstream 🧪\r\n第二行 <example>& \t\n"
	const marker = "\n\n原始错误：\n"
	plan := func(text string, limit int) TurnErrorNotice {
		return PlanTurnError("解释", text, "time", "fixture", "reason", "version", MaxUTF16*3, func(notice string) bool {
			return UTF16Units(notice) <= limit
		})
	}
	in := plan(original, MaxUTF16)
	require.Contains(t, in.Text, marker+original+"\n\n发生时间：")
	require.Empty(t, in.Attachment)
	require.Equal(t, in, plan(original, UTF16Units(in.Text)))
	out := plan(original, UTF16Units(in.Text)-1)
	require.Equal(t, []byte(original), []byte(out.Attachment))
	require.NotContains(t, out.Text, original)
	require.Contains(t, out.AfterUpload(true), "原始错误见附件："+TurnErrorFilename)
	require.NotContains(t, out.AfterUpload(false), "原始错误见附件")
	require.NotContains(t, plan("", MaxUTF16).Text, marker)
}

func TestPlanModelTurnErrorShowsLocalErrorWithoutMatching(t *testing.T) {
	const unknown = "  unknown fixture error 🧪\r\n第二行 \t "
	for _, err := range []error{errors.New(unknown), fmt.Errorf("proxy: %w", codex.ErrLocalProxyProtocol)} {
		plan := func(fits bool) TurnErrorNotice {
			return PlanModelTurnError(err, "", "time", "fixture", "reason", "version", MaxUTF16*3, func(string) bool { return fits })
		}
		inline := plan(true)
		require.Contains(t, inline.Text, "本地错误：\n"+err.Error()+"\n\n发生时间：")
		require.NotContains(t, inline.Text, "原始错误：")
		file := plan(false)
		require.Equal(t, err.Error(), file.Attachment)
		require.Contains(t, file.AfterUpload(true), "本地错误见附件："+TurnErrorFilename)
	}
}

func TestPlanModelTurnErrorKeepsEventEnvelopeOutOfNoticeAndFile(t *testing.T) {
	const message = "  上游失败🧪\r\n第二行 \t "
	const envelope = `{"type":"response.failed","response":{"error":{"message":"fixture"},"encrypted_content":"sibling-fixture"}}`
	err := model.WithProviderEventDiagnostic(codex.ErrRateLimited, envelope, message, len(envelope))
	require.ErrorIs(t, err, codex.ErrRateLimited)
	require.Contains(t, err.Error(), "sibling-fixture")
	plan := func(fits bool) TurnErrorNotice {
		return PlanModelTurnError(err, "解释", "time", "fixture", "reason", "version", MaxUTF16*3, func(string) bool { return fits })
	}
	inline := plan(true)
	require.Contains(t, inline.Text, "原始错误：\n"+message+"\n\n发生时间：")
	require.NotContains(t, inline.Text, "sibling-fixture")
	file := plan(false)
	require.Equal(t, message, file.Attachment)
	require.NotContains(t, file.Text, "sibling-fixture")

	err = model.WithProviderEventDiagnostic(codex.ErrRateLimited, envelope, "", len(envelope))
	withoutOriginal := plan(true)
	require.Contains(t, withoutOriginal.Text, "本地错误：\n"+codex.ErrRateLimited.Error())
	require.NotContains(t, withoutOriginal.Text, "sibling-fixture")
}

func TestArkResponsesFailureNotices(t *testing.T) {
	const sse = "text/event-stream"
	const badGateway = "ark-agent-plan inference HTTP 502"
	const unauthorized = "  " + `{"error":{"code":"invalid_api_key","message":"private fixture"}}` + "\r\n"
	const requestID = "id: req-17\nupstream unavailable"
	const failure = `data: {"type":"response.failed","response":{"error":{"message":"  busy\r\n工单  "},"encrypted_content":"fixture-sibling"}}` + "\n\n"
	const delta = `data: {"type":"response.output_text.delta","delta":"fixture-delta"}` + "\n\n"
	const tool = `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","name":"read_file","call_id":"call_fixture","arguments":"[]"}]}}` + "\n\n"
	large := strings.Repeat("雪", 5000)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	for _, tc := range []struct {
		name, media, wire, contentRange, original, local, reason string
		status                                                   int
		attach                                                   bool
	}{
		{name: "SSE inline", status: 502, media: sse, wire: failure, original: "  busy\r\n工单  "},
		{name: "SSE short with empty ID and rewritten media", status: 502, media: "text/plain", wire: "id\n" + delta + failure, original: "  busy\r\n工单  "},
		{name: "SSE long with empty ID, prior delta and rewritten media", status: 502, media: "text/plain", wire: "id\n" + delta + strings.Replace(failure, `  busy\r\n工单  `, large, 1), original: large, attach: true},
		{name: "SSE half frame", status: 502, media: sse, wire: failure[:len(failure)-5], local: badGateway},
		{name: "SSE half frame with ignored field and rewritten media", status: 502, media: "text/plain", wire: "ignored: prelude\r\nid\r\n" + failure[:len(failure)-5], local: badGateway},
		{name: "SSE missing blank delimiter", status: 502, media: sse, wire: strings.TrimSuffix(failure, "\n"), local: badGateway},
		{name: "SSE ambiguous fields", status: 502, media: sse, wire: `data: {"type":"error","message":"fixture-one","error":{"message":"fixture-two"}}` + "\n\n", local: badGateway},
		{name: "SSE duplicate keys", status: 502, media: sse, wire: `data: {"type":"error","message":"fixture-one","message":"fixture-two"}` + "\n\n", local: badGateway},
		{name: "SSE control bytes stay in TXT", status: 502, media: sse, wire: `data: {"type":"error","message":"\u001b[31mbusy\u001b[0m"}` + "\n\n", original: "\x1b[31mbusy\x1b[0m", attach: true},
		{name: "partial content", status: 206, media: "text/plain", wire: "part", contentRange: "bytes 0-3/100", local: "ark-agent-plan inference HTTP 206"},
		{name: "accepted receipt", status: 202, media: "application/json", wire: `{"id":"fixture-task"}`, local: "ark-agent-plan inference HTTP 202"},
		{name: "ordinary 401 JSON with streaming header", status: 401, media: sse, wire: unauthorized, original: unauthorized},
		{name: "ordinary text with request ID", status: 502, media: "text/plain", wire: requestID, original: requestID},
		{name: "ordinary JSON", status: 502, media: "application/json", wire: "  {\"error\":\"busy\"}\r\n", original: "  {\"error\":\"busy\"}\r\n"},
		{name: "ordinary text", status: 502, media: "text/plain", wire: "  busy\r\n", original: "  busy\r\n"},
		{name: "invalid tool call", status: 200, media: sse, wire: tool, local: "invalid or incomplete Ark Agent Plan response: tool_call_invalid", reason: "tool_call_invalid"},
		{name: "no stream error message", status: 200, media: sse, wire: `data: {"type":"response.failed","response":{"encrypted_content":"fixture-sibling"}}` + "\n\n", local: "invalid or incomplete Ark Agent Plan response: sse_response_failed", reason: "sse_response_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			http.DefaultTransport = noticeTestTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				requests++
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", tc.media)
				w.Header().Set("Content-Length", fmt.Sprint(len(tc.wire)))
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				w.WriteHeader(tc.status)
				_, _ = w.WriteString(tc.wire)
				return w.Result(), nil
			})
			p, err := codex.NewArkPlanModel("fixture", "", "", "fixture-only")
			require.NoError(t, err)
			_, err = p.WithTools(tools.New(t.TempDir())).Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
			require.Error(t, err)
			require.Equal(t, 1, requests)
			if tc.status == http.StatusUnauthorized {
				require.EqualError(t, err, "ark-agent-plan inference HTTP 401")
				require.NotErrorIs(t, err, codex.ErrLoginRequired)
			}
			if tc.reason != "" {
				require.ErrorIs(t, err, codex.ErrProtocol)
				require.ErrorIs(t, err, codex.ErrArkPlanProtocol)
				require.EqualError(t, err, tc.local)
				reason, _ := ModelTurnErrorDetails(err)
				require.Equal(t, "ark_plan_protocol", reason)
				core, logs := observer.New(zap.WarnLevel)
				LogTurnError(zap.New(core), "model failure", err, err.Error(), reason, time.Now())
				entry := logs.All()[0].ContextMap()
				require.Equal(t, tc.reason, entry["protocol_reason"])
				require.Equal(t, "ark_plan_protocol", entry["reason"])
			}
			reason, _ := ModelTurnErrorDetails(err)
			plan := PlanModelTurnError(err, "", "time", "fixture", reason, "version", MaxUTF16*3, func(text string) bool {
				return UTF16Units(text) <= MaxUTF16
			})
			if tc.reason != "" {
				require.Contains(t, plan.Text, "排障编号：fixture · ark_plan_protocol")
			}
			for _, not := range []string{"data: ", "fixture-sibling", "fixture-delta", "fixture-task", "fixture-one", "fixture-two", "Codex"} {
				require.NotContains(t, plan.Text, not)
				require.NotContains(t, plan.Attachment, not)
			}
			if tc.attach {
				require.Equal(t, tc.original, plan.Attachment)
				require.Contains(t, plan.AfterUpload(true), "原始错误见附件：")
			} else if tc.original != "" {
				require.Empty(t, plan.Attachment)
				require.Contains(t, plan.Text, "原始错误：\n"+tc.original+"\n\n发生时间：")
			} else {
				require.Empty(t, plan.Attachment)
				require.NotContains(t, plan.Text, "原始错误：")
				require.Contains(t, plan.Text, "本地错误：\n"+tc.local+"\n\n发生时间：")
			}
		})
	}
}

type noticeTestTransport func(*http.Request) (*http.Response, error)

func (f noticeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBuildVersionContextScope(t *testing.T) {
	base := t.Context()
	first := WithBuildVersion(base, "first")
	second := WithBuildVersion(first, "second")
	assert.Empty(t, BuildVersion(base))
	assert.Equal(t, "first", BuildVersion(first))
	assert.Equal(t, "second", BuildVersion(second))
}

func TestLogTurnErrorUsesSelectedDiagnostic(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core).With(zap.String("turn_id", "fixture"))
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.FixedZone("fixture", 8*60*60))
	err := fmt.Errorf("private fixture text: %w", codex.ErrProtocol)
	timestamp := LogTurnError(logger, "turn failed", err, "selected diagnostic", "codex_protocol", now)
	assert.Equal(t, "2026-12-05T10:00:00+08:00", timestamp)
	entries := logs.FilterMessage("turn failed").All()
	require.Len(t, entries, 1)
	assert.Equal(t, map[string]any{
		"turn_id":         "fixture",
		"reason":          "codex_protocol",
		"error_type":      fmt.Sprintf("%T", err),
		"error":           "selected diagnostic",
		"occurred_at":     timestamp,
		"protocol_reason": "unspecified",
	}, entries[0].ContextMap())
}

type requestFailureTransport struct{ cause error }

func (tr requestFailureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	return nil, tr.cause
}

func TestLogTurnErrorIncludesCodexInferenceRequestReason(t *testing.T) {
	const private = "fixture private proxy password"
	defaultTransport := http.DefaultTransport
	http.DefaultTransport = requestFailureTransport{cause: fmt.Errorf("%s: %w", private, io.EOF)}
	t.Cleanup(func() { http.DefaultTransport = defaultTransport })

	state := t.TempDir()
	require.NoError(t, os.Chmod(state, 0700))
	tokens := fmt.Sprintf(`{"access_token":"fixture-access","refresh_token":"fixture-refresh","account_id":"fixture-account","expires_at":%q}`,
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	require.NoError(t, os.WriteFile(filepath.Join(state, "tokens.json"), []byte(tokens), 0600))
	session, err := codex.NewSession(state)
	require.NoError(t, err)
	p, err := codex.NewModel(session, "fixture-model", "", "")
	require.NoError(t, err)
	_, err = p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
	require.ErrorIs(t, err, io.EOF)
	err = fmt.Errorf("turn: %w", err)

	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	reason, detail := ModelTurnErrorDetails(err)
	assert.Empty(t, reason)
	assert.Empty(t, detail)
	LogTurnError(logger, "turn failed", err, err.Error(), "model_error", time.Now())
	entries := logs.All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	assert.Equal(t, "eof", fields["codex_request_reason"])
	assert.Equal(t, "model_error", fields["reason"])
	assert.Equal(t, "turn: send Codex inference request: Codex HTTP request failed", fields["error"])
	assert.NotContains(t, fmt.Sprint(fields), private)
}

func TestSharedTurnErrorDetails(t *testing.T) {
	t.Run("specific compaction failure precedes general failures", func(t *testing.T) {
		err := errors.Join(conversation.ErrHistory, conversation.ErrCompaction, conversation.ErrCompactionRebuild)
		reason, detail := SharedTurnErrorDetails(err)
		assert.Equal(t, "compaction_rebuild_failed", reason)
		assert.Equal(t, "上下文压缩已保存，本轮暂时无法使用更新后的上下文回复。", detail)
	})
	t.Run("unmatched error leaves classification to caller", func(t *testing.T) {
		reason, detail := SharedTurnErrorDetails(errors.New("fixture"))
		assert.Empty(t, reason)
		assert.Empty(t, detail)
	})
}

func TestModelFailureNoticeForCompactionStreamDeadline(t *testing.T) {
	const (
		private = "https://fixture-user:fixture-password@fixture.invalid/response?token=fixture-key"
		payload = "private-partial-stream"
	)
	d := model.BeginInferenceDiagnostic()
	d.Response(&http.Response{StatusCode: http.StatusOK}, true)
	_, err := io.Copy(io.Discard, d.TrackBody(strings.NewReader(payload)))
	require.NoError(t, err)
	d.ObserveTerminal("not-a-known-event-" + private)
	cause := fmt.Errorf("%s: %w", private, context.DeadlineExceeded)
	failure := fmt.Errorf("%w: %w", conversation.ErrCompaction, d.Wrap(t.Context(), cause))
	require.ErrorIs(t, failure, context.DeadlineExceeded)
	assert.Empty(t, d.Terminal())

	for _, fits := range []bool{true, false} {
		notice := PlanModelTurnError(failure, "", "time", "fixture", "compaction_failed", "version", MaxUTF16*3, func(string) bool { return fits })
		assert.Contains(t, notice.Text, "上下文压缩失败，原历史已保留。")
		assert.Contains(t, notice.Text, "已收到 HTTP 200；读取模型流时超时（已收到流式数据，但未收到结束标记）")
		assert.Contains(t, notice.Text, "具体原因尚未确定。")
		assert.Contains(t, notice.Text, "排障编号：fixture · compaction_failed")
		assert.NotContains(t, notice.Text, private)
		assert.NotContains(t, notice.Text, payload)
		assert.Empty(t, notice.Attachment)
	}

	core, entries := observer.New(zap.WarnLevel)
	LogTurnError(zap.New(core), "model failure", failure, "safe fixture", "compaction_failed", time.Now())
	require.Len(t, entries.All(), 1)
	fields := entries.All()[0].ContextMap()
	assert.Equal(t, "stream", fields["model_failure_stage"])
	assert.Equal(t, "timeout", fields["model_failure_kind"])
	assert.EqualValues(t, http.StatusOK, fields["model_http_status"])
	assert.Equal(t, true, fields["model_received_body"])
	assert.Empty(t, fields["model_terminal"])
	assert.NotContains(t, fmt.Sprint(fields), private)
	assert.NotContains(t, fmt.Sprint(fields), payload)
}

func TestInferenceFailureDescriptionUsesOnlyObservedFacts(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    model.InferenceDiagnostic
		want string
	}{
		{name: "before headers", d: model.InferenceDiagnostic{Stage: model.InferenceRequest, Problem: model.InferenceTimeout}, want: "未收到 HTTP 响应"},
		{name: "known rejection", d: model.InferenceDiagnostic{Stage: model.InferenceHTTP, Status: 429}, want: "已收到 HTTP 429"},
		{name: "elapsed", d: model.InferenceDiagnostic{Stage: model.InferenceStream, Status: 200, Problem: model.InferenceTimeout, ReceivedBody: true, Elapsed: 300*time.Second + 16*time.Millisecond}, want: "请求耗时约 300 秒"},
		{name: "non-stream body", d: model.InferenceDiagnostic{Stage: model.InferenceBody, Status: 200, Problem: model.InferenceReadInterrupted, ReceivedBody: true}, want: "读取响应正文时中断（已收到部分响应正文）"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := describeInferenceFailure(tc.d)
			assert.Contains(t, got, tc.want)
			assert.NotContains(t, got, "HTTP 0")
		})
	}
}

func TestLocalInferenceExplanationKeepsCompactionContext(t *testing.T) {
	paused := &model.InferencePausedError{Failures: 11, ResumeAt: time.Date(2027, 1, 1, 16, 30, 0, 0, time.UTC)}
	err := fmt.Errorf("fixture private wrapper: %w: %w", conversation.ErrCompaction, paused)
	_, detail := ModelTurnErrorDetails(err)
	const message = "模型调用已暂停：5 分钟内累计失败 11 次，预计北京时间 01-02 00:30:00 恢复。"
	require.Equal(t, "上下文压缩失败，原历史已保留。\n"+message, ModelFailureExplanation(err, detail))
	notice := PlanModelTurnError(err, "", "time", "turn", "compaction_failed", "version", 2048, func(string) bool { return true })
	assert.Contains(t, notice.Text, "原历史已保留")
	assert.Equal(t, 1, strings.Count(notice.Text, message))
	assert.NotContains(t, notice.Text, "fixture private wrapper")
	assert.NotContains(t, notice.Text, "HTTP")
	assert.Empty(t, notice.Attachment)
}
