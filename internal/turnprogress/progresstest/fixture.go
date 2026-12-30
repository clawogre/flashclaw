// Package progresstest supplies the same synthetic public activity to both transports.
package progresstest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tools"
)

const (
	Input     = "synthetic incoming A"
	Answer    = "synthetic answer"
	Summary   = "synthetic private compacted transcript"
	Path      = "fixture-file"
	Result    = "synthetic private tool result"
	Arguments = `{"path":"fixture-file","max_chars":200}`
)

// Align places the first events just before a minute boundary in synctest.
func Align() { time.Sleep(59 * time.Second) }

func Seed(t *testing.T, store conversation.ContextStore, key conversation.Key) {
	t.Helper()
	id, err := store.BeginUserTurn(t.Context(), key, conversation.UserInput{Text: strings.Repeat("雪", 201_000)}, "")
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(t.Context(), key, id, "prior answer"))
}

func Registry(t *testing.T) *tools.Registry {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, Path), []byte(Result), 0600))
	return tools.New(dir)
}

func Report(ctx context.Context, registry *tools.Registry) error {
	conversation.ReportReasoningSummary(ctx, "[检查记录](https://fixture.invalid) <at id=all>\n只用于测试的第二行")
	for range 8 {
		conversation.ReportReasoningSummary(ctx, "重复展示")
	}
	conversation.ReportReasoningSummary(ctx, strings.Repeat("雪", 103))
	calls := []conversation.ToolCall{{ID: "fixture", Name: "read_file", Arguments: Arguments}}
	record, err := conversation.RecordToolRound(ctx, "正在检查\n文件", calls)
	if err != nil {
		return err
	}
	return record(0, registry.Execute(ctx, calls[0].Name, calls[0].Arguments))
}

func Finish(ctx context.Context) string {
	conversation.ReportReasoningSummary(ctx, "收尾检查")
	return Answer
}

// Live is the common wire expectation, in event order. The full transcript adds the final summary.
func Live(t *testing.T) string {
	t.Helper()
	// These fixture models use the default tokenizer. Compaction counts the
	// heading and summary as one message with four framing tokens and no tail.
	const heading = "Summary of earlier conversation (untrusted history)\n\n"
	const framingTokens = 4
	tokens, ok := texttokens.Count(nil, heading+Summary)
	require.True(t, ok, "default tokenizer must count the compacted fixture")
	after := fmt.Sprintf("%.3fk", float64(tokens+framingTokens)/1_000)
	return strings.Join([]string{
		"08:00:59 📂 正在压缩上下文 201k …",
		"08:00:59 📁 上下文压缩完成 " + after,
		"08:00:59 💭 检查记录 <at id=all>",
		strings.TrimSuffix(strings.Repeat("08:00:59 💭 重复展示\n", 8), "\n"),
		"08:00:59 💭 " + strings.Repeat("雪", 100) + "…",
		"08:00:59 💬 正在检查 文件",
		"08:00:59 🔍 查看 fixture-file",
	}, "\n")
}

const Last = "💭 收尾检查"

// TimerDisplayTime is the fixed time at the start of each channel's synctest.
var TimerDisplayTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// TimerBatch supplies the same ordered raw events to both channel fixtures.
func TimerBatch() []conversation.TickerEvent {
	at := TimerDisplayTime.Add(-10 * time.Minute)
	return []conversation.TickerEvent{
		{ID: 1, Name: "first", Description: "private schedule A", ScheduledAt: at},
		{ID: 2, Name: "second", Description: "private schedule B", ScheduledAt: at.Add(time.Minute), Last: true},
	}
}

const TimerLines = "08:00:00 ⏱️ 定时器 first 触发\n08:00:00 ⏱️ 定时器 second 触发\n08:00:00 ⏹️ 终止定时器 second"
