package telegram

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/workspace"
)

func TestIndependentWorkCompletesBeforeQuestion(t *testing.T) {
	const title = "Should the report be short or detailed?"
	const marker = "independent work completed"
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			shared, err := workspace.WithSharedPrompt("Fixture", workspace.Layout{}, "")
			require.NoError(t, err)
			ctx, requests, provider := tickerTestProviderWithPrompt(t, backend, workspace.TelegramPrompt(shared))
			lane := openTestLane(t, tickerTestKey)
			queue, outputs, _ := startTickerTopic(t, ctx, provider, lane.History, lane.History)
			path := filepath.Join(t.TempDir(), "independent.txt")
			text := "Write the independent marker file now. Separately, ask whether the report should be short or detailed."
			require.True(t, queue.enqueue(incoming{messageID: 1, directText: true, text: text}))
			first := waitTicker(t, ctx, requests)
			require.Contains(t, first.prompt, "先推进已授权且独立的步骤，再用 `ask_question` 提问")
			require.True(t, first.tools["write_file"])
			require.True(t, first.tools["ask_question"])
			// Send the independent action as its own tool round; do not change
			// the terminal question contract or require parallel questioning.
			first.reply <- tickerTestResponse{calls: []tickerTestCall{{
				"independent", "write_file", fmt.Sprintf(`{"path":%q,"content":%q,"create":true}`, path, marker),
			}}}
			second := waitTicker(t, ctx, requests)
			require.Contains(t, second.items, tickerTestItem{kind: "call", id: "independent", text: "write_file"})
			require.Equal(t, "result", second.items[len(second.items)-1].kind)
			require.Equal(t, "independent", second.items[len(second.items)-1].id)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, marker, string(got))
			second.reply <- tickerTestResponse{calls: []tickerTestCall{{
				"dependent", "ask_question", fmt.Sprintf(`{"question":%q,"options":["Short","Detailed"],"mode":"single"}`, title),
			}}}
			for {
				out := waitTicker(t, ctx, outputs)
				if out.method != "sendMessage" || out.form.Get("text") != title {
					continue
				}
				require.Equal(t, strconv.Itoa(tickerTestKey.ThreadID), out.form.Get("message_thread_id"))
				var buttons models.InlineKeyboardMarkup
				require.NoError(t, json.Unmarshal([]byte(out.form.Get("reply_markup")), &buttons))
				require.Len(t, buttons.InlineKeyboard, 2)
				require.Equal(t, "Short", buttons.InlineKeyboard[0][0].Text)
				require.Equal(t, "Detailed", buttons.InlineKeyboard[1][0].Text)
				break
			}
			_, saved := loadContextTestTurns(t, lane.History, tickerTestKey)
			require.Len(t, saved, 1)
			require.Contains(t, saved[0].Assistant, title)
			require.Len(t, saved[0].ToolRounds, 2)
		})
	}
}
