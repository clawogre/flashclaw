package turnprogress

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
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
