package turnprogress

import (
	"errors"
	"fmt"
	"io"
	"net/http"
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
)

func TestFormatTurnErrorUTF16Boundary(t *testing.T) {
	const (
		heading           = "⚠️ FlashClaw 未完成本轮\n处理超时。"
		diagnosticHeading = "\n\n原始错误：\n"
		timestamp         = "2026-12-05T10:00:00+08:00"
		metadata          = "\n\n发生时间：" + timestamp + "\n排障编号：fixture · deadline_exceeded\nFlashClaw：vfixture"
	)
	// U+1F9EA occupies two UTF-16 units. The fixed text above is all BMP.
	diagnostic := strings.Repeat("a", MaxUTF16-len([]rune(heading+diagnosticHeading+metadata))-2) + "🧪"
	format := func(diagnostic string) string {
		return FormatTurnError("处理超时。", diagnostic, timestamp, "fixture", "deadline_exceeded", "vfixture", MaxUTF16)
	}
	assert.Equal(t, heading+diagnosticHeading+diagnostic+metadata, format(diagnostic))
	assert.Equal(t, heading+metadata, format(diagnostic+"a"))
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
