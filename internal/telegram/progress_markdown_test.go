package telegram

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func isProgressRich(raw string) bool {
	var rich struct{ Markdown string }
	return json.Unmarshal([]byte(raw), &rich) == nil && strings.HasPrefix(rich.Markdown, "> ")
}

func isRichReply(out contextTestOutput) bool {
	return out.method == "sendRichMessage" && !isProgressRich(out.form.Get("rich_message"))
}

func testProgressMarkdown(t *testing.T, form url.Values) string {
	t.Helper()
	assert.False(t, form.Has("text"), "legacy text field")
	assert.False(t, form.Has("entities"), "legacy entities field")
	assert.False(t, form.Has("parse_mode"), "legacy parse mode")
	var rich map[string]string
	if assert.NoError(t, json.Unmarshal([]byte(form.Get("rich_message")), &rich)) {
		assert.Len(t, rich, 1, "rich progress should only contain Markdown")
	}
	return rich["markdown"]
}

var (
	testProgressTimestamp = regexp.MustCompile("^\x60([0-9]{2}:[0-9]{2}:[0-9]{2})\x60 ")
	testProgressEscape    = regexp.MustCompile(`\\([[:punct:]])`)
)

// Project the wire representation back to the progress lines for tests of
// ordering, timing and limits. Markup in the body remains visible to assertions.
func testProgressText(t *testing.T, form url.Values) string {
	t.Helper()
	lines := strings.Split(testProgressMarkdown(t, form), "\n")
	for i, line := range lines {
		assert.True(t, strings.HasPrefix(line, "> "), "quote line %q", line)
		line = strings.TrimPrefix(line, "> ")
		if i < len(lines)-1 {
			body, ok := strings.CutSuffix(line, "  ")
			assert.True(t, ok, "hard break after %q", line)
			assert.Equal(t, strings.TrimRight(body, " \t"), body, "normalized trailing spaces")
			line = body
		}
		lines[i] = testProgressEscape.ReplaceAllString(testProgressTimestamp.ReplaceAllString(line, "$1 "), "$1")
	}
	return strings.Join(lines, "\n")
}

func testDisplayText(t *testing.T, form url.Values) string {
	t.Helper()
	raw := form.Get("rich_message")
	switch {
	case isProgressRich(raw):
		return testProgressText(t, form)
	case raw != "":
		return testRichMarkdown(t, raw)
	default:
		return form.Get("text")
	}
}

func TestRichProgressKeepsInlineCodeAndEscapesStructuralSyntax(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
	}{
		{
			name: "matched and unmatched backticks on adjacent lines",
			text: "08:00:00 🧠 **Review** `line` then `unfinished \t\n08:00:01 💬 ``a ` b`` and `<node>[0]`",
			want: "> `08:00:00` 🧠 **Review** `line` then \\`unfinished  \n> `08:00:01` 💬 ``a ` b`` and `<node>[0]`",
		},
		{
			name: "escaped backtick before real code",
			text: "08:00:00 💬 escaped \\` followed by `code`",
			want: "> `08:00:00` 💬 escaped \\\\\\` followed by `code`",
		},
		{
			name: "raw media and tags are displayed as text",
			text: "08:00:00 🛠️ ![image](https://fixture.invalid) <iframe> &lt;widget&gt;\\",
			want: "> `08:00:00` 🛠️ !\\[image\\](https://fixture.invalid) \\<iframe\\> \\&lt;widget\\&gt;\\\\",
		},
		{
			name: "links adjacent to escaped markup",
			text: "08:00:00 💬 [report](https://example.org/a(b)) ![image](https://example.org/a) <b> \\[escaped](url) [ref][id]",
			want: "> `08:00:00` 💬 [report](https://example.org/a(b)) !\\[image\\](https://example.org/a) \\<b\\> \\\\\\[escaped\\](url) \\[ref\\]\\[id\\]",
		},
		{
			name: "legacy snapshot with structural markers",
			text: "  > previous\n1. plain label\n🔴 服务正在退出…\n08:00:01 🟢 服务已经重启",
			want: "> \\> previous  \n> 1\\. plain label  \n> 🔴 服务正在退出…  \n> `08:00:01` 🟢 服务已经重启",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, richProgress(tc.text, progressFormatting{}).Markdown)
		})
	}
}

func TestProgressInlineMarkdownOnWire(t *testing.T) {
	const link = "[检查记录](https://example.org/report)"
	for _, tc := range []struct {
		name   string
		report func(progressSegment)
		want   string
	}{
		{
			name:   "assistant round text",
			report: func(p progressSegment) { p.reportToolRoundText(link + " __init__.py") },
			want:   "💬 " + link + " __init__.py",
		},
		{
			name:   "reasoning summary",
			report: func(p progressSegment) { p.reportSummary(link + " __init__.py") },
			want:   "🧠 " + link + " __init__.py",
		},
		{
			name:   "tool path",
			report: func(p progressSegment) { p.reportActivity("read_file", "__init__.py") },
			want:   `🔍 查看 \_\_init\_\_.py`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, calls := newReasoningSummaryTestBot(t, nil)
				state := new(topicShutdown)
				ctx := context.WithValue(t.Context(), topicShutdownKey{}, state)
				outbox := newTelegramOutbox(ctx, zap.NewNop())
				defer outbox.close()
				ctx = context.WithValue(ctx, outboxKey{}, outbox)
				key := reasoningSummaryTestTopic
				progress := startTurnProgress(ctx, b, key)
				defer progress.finish()
				tc.report(progress)
				first := nextReasoningSummaryCall(t, calls, "sendRichMessage")
				want := "> `08:00:00` " + tc.want
				require.Equal(t, want, testProgressMarkdown(t, first))

				progress.reportSummary("next")
				progress.finish()
				checkEdit := func(want string) {
					t.Helper()
					edit := nextReasoningSummaryCall(t, calls, "editMessageText")
					require.Equal(t, "815", edit.Get("message_id"))
					require.Equal(t, want, testProgressMarkdown(t, edit))
				}
				want += "  \n> `08:00:00` 🧠 next"
				checkEdit(want)

				shutdown := state.publish(ctx, b, key, []string{shutdownProgressLine}, zap.NewNop())
				want += "  \n> `08:00:00` " + shutdownProgressLine
				checkEdit(want)
				_, err := announceRestart(ctx, b, key, recoveryReceipt(shutdown))
				require.NoError(t, err)
				checkEdit(want + "  \n> `08:00:00` " + restartProgressLine)
			})
		})
	}
}
