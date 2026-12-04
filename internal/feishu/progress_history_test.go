package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func TestFastTurnProgressCardRequiresPublicHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary string
	}{
		{name: "no public event"},
		{name: "blank event", summary: " \n\t"},
		{name: "public event", summary: "检查已完成"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Signal completion before the first refresh to exercise the fast path
			// without depending on SQLite or the scheduling of a real timer.
			history := &progressHistory{phase: progressSaving}
			history.append("🧠 ", tc.summary)
			finished := make(chan string, 1)
			finished <- progressDone
			var creates []string
			b := bot{logger: zap.NewNop(), cards: &progressCards{
				create: func(_ context.Context, source, content string) (string, error) {
					assert.Equal(t, "om_fast", source)
					creates = append(creates, content)
					return "om_fast_card", nil
				},
				update: func(context.Context, string, string) error {
					t.Error("fast turn patched a card")
					return nil
				},
			}}
			b.runProgress(t.Context(), "om_fast", history, finished)
			if strings.TrimSpace(tc.summary) == "" {
				assert.Empty(t, creates)
			} else {
				assert.Equal(t, []string{progressDone + "\n🧠 " + tc.summary}, creates)
			}
		})
	}
}

type progressFixtureModel struct{ modelFunc }

func (progressFixtureModel) Summarize(_ context.Context, _ string) (string, error) {
	return "private compacted transcript", nil
}

func TestFeishuPublicProgressHistoryThroughTurn(t *testing.T) {
	synctest.Test(t, testFeishuPublicProgressHistoryThroughTurn)
}

func testFeishuPublicProgressHistoryThroughTurn(t *testing.T) {
	type cardCall struct {
		id, content string
		create      bool
	}
	cards := make(chan cardCall, 16)
	posted := make(chan incoming, 2)
	completed := make(chan string, 2)
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	const inputA, inputB = "private incoming A", "private incoming B"
	const firstA = "🧠 <at id=all>检查合成记录</at>\n💬 正在检查 文件\n工具 · 查看文件"
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "private-path"), []byte("private result"), 0600))
	registry := tools.New(workspace)

	b := bot{
		cfg: fixtureConfig, state: t.TempDir(), logger: zap.NewNop(),
		model: progressFixtureModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
			release := releaseB
			if messages[len(messages)-1].Content == inputA {
				release = releaseA
				conversation.ReportReasoningSummary(ctx, "<at id=all>检查合成记录</at>")
				calls := []conversation.ToolCall{{ID: "fixture", Name: "read_file", Arguments: `{"path":"private-path"}`}}
				record, err := conversation.RecordToolRound(ctx, "正在检查\n文件", calls)
				if err != nil {
					return "", err
				}
				if err := record(0, registry.Execute(ctx, calls[0].Name, calls[0].Arguments)); err != nil {
					return "", err
				}
			} else {
				conversation.ReportReasoningSummary(ctx, "B 的过程")
			}
			select {
			case <-release:
				conversation.ReportReasoningSummary(ctx, "收尾检查")
				return "synthetic answer", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}},
		cards: &progressCards{
			create: func(_ context.Context, source, content string) (string, error) {
				id := source + "_card"
				cards <- cardCall{id: id, content: content, create: true}
				return id, nil
			},
			update: func(_ context.Context, id, content string) error {
				cards <- cardCall{id: id, content: content}
				return nil
			},
		},
		reply: func(_ context.Context, in incoming, content string) error {
			assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic answer"}]]}}`, content)
			posted <- in
			return nil
		},
	}
	ctx := t.Context()
	store, err := sqlite.Open(ctx, b.historyPath("oc_private"))
	require.NoError(t, err)
	key := conversation.Key{}
	prior, err := store.BeginTurn(ctx, key, strings.Repeat("雪", 201_000))
	if err == nil {
		err = store.FinishTurn(ctx, key, prior, "prior answer")
	}
	require.NoError(t, store.Close())
	require.NoError(t, err)

	q := newInbox(ctx, func(ctx context.Context, in incoming) {
		b.turn(ctx, in)
		completed <- in.id
	})
	defer q.close()
	private := fixtureEvent(t)
	private.Event.Message.MessageId = new("om_A")
	private.Event.Message.Content = new(`{"text":"private incoming A"}`)
	group := fixtureEvent(t)
	fixtureGroup(group.Event.Message)
	group.Event.Message.MessageId = new("om_B")
	group.Event.Message.Content = new(`{"text":"@_user_1 private incoming B"}`)
	require.NoError(t, b.receiver(q)(ctx, private))
	require.NoError(t, b.receiver(q)(ctx, group))

	const compaction = "📂 正在压缩上下文 201k …\n📁 上下文压缩完成 0.025k"
	wantLive := map[string]string{
		"om_A_card": compaction + "\n" + firstA,
		"om_B_card": "🧠 B 的过程",
	}
	created := map[string]int{}
	checkCall := func(call cardCall) {
		t.Helper()
		if call.create {
			created[call.id]++
		}
		assert.Contains(t, []string{"om_A_card", "om_B_card"}, call.id)
		for _, private := range []string{inputA, inputB, "private-path", "private result", "private compacted transcript"} {
			assert.NotContains(t, call.content, private)
		}
	}
	for len(wantLive) > 0 {
		call := receive(t, cards)
		checkCall(call)
		if want, pending := wantLive[call.id]; pending && strings.HasSuffix(call.content, "\n"+want) {
			delete(wantLive, call.id)
		}
	}

	close(releaseB)
	assert.Equal(t, incoming{chat: "oc_group", id: "om_B", text: inputB}, receive(t, posted))
	assert.Equal(t, "om_B", receive(t, completed))
	close(releaseA)
	assert.Equal(t, incoming{chat: "oc_private", id: "om_A", text: inputA}, receive(t, posted))
	assert.Equal(t, "om_A", receive(t, completed))
	// Closing the inbox cancels live turns. Join each turn before shutting it down
	// so the assertions below observe successful completion on its own merits.
	q.close()

	final := map[string]string{}
	for len(cards) > 0 {
		call := <-cards
		checkCall(call)
		switch {
		case strings.HasPrefix(call.content, progressDone+"\n"):
			assert.False(t, call.create, "terminal status must patch the existing card")
			assert.NotContains(t, final, call.id)
			final[call.id] = call.content
		case strings.HasPrefix(call.content, progressCanceled), strings.HasPrefix(call.content, progressFailed):
			t.Errorf("unexpected terminal state on %s: %q", call.id, call.content)
		}
	}
	assert.Equal(t, map[string]string{
		"om_A_card": progressDone + "\n" + compaction + "\n" + firstA + "\n🧠 收尾检查",
		"om_B_card": progressDone + "\n🧠 B 的过程\n🧠 收尾检查",
	}, final)
	assert.Equal(t, map[string]int{"om_A_card": 1, "om_B_card": 1}, created)
	var card struct {
		Elements []struct {
			Text map[string]string `json:"text"`
		} `json:"elements"`
	}
	require.NoError(t, json.Unmarshal([]byte(progressContent(final["om_A_card"])), &card))
	require.Len(t, card.Elements, 1)
	assert.Equal(t, map[string]string{"tag": "plain_text", "content": final["om_A_card"]}, card.Elements[0].Text)
}

func TestProgressHistoryBoundsAndMergesAdjacentRepeats(t *testing.T) {
	history := &progressHistory{}
	long := strings.Repeat("雪", progressMaxRunes+1)
	history.append("🧠 ", long)
	history.append("🧠 ", long)
	for i := range progressMaxLines * 4 {
		history.append("💬 ", fmt.Sprintf("过程 %d", i))
	}
	content, visible := history.snapshot(progressDone)
	assert.True(t, visible)
	lines := strings.Split(content, "\n")
	require.Len(t, lines, progressMaxLines+2)
	assert.Equal(t, progressDone, lines[0])
	assert.Equal(t, "🧠 "+strings.Repeat("雪", progressMaxRunes)+"…", lines[1])
	assert.Equal(t, fmt.Sprintf("💬 过程 %d", progressMaxLines-2), lines[progressMaxLines])
	assert.Equal(t, "… 后续过程已省略", lines[progressMaxLines+1])
}
