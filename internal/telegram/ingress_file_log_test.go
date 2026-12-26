package telegram

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestTelegramUpdateFileLogDistinguishesDuplicateUpdatesAndCallbacks(t *testing.T) {
	_, channels := storetest.Open(t, t.TempDir())
	dir, workspace := filepath.Join(t.TempDir(), "log"), t.TempDir()
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	synctest.Test(t, func(t *testing.T) {
		f := startQuestionFixture(t, questionTestKey, nil, func(ctx context.Context, backend conversation.Model, opts []bot.Option, _ <-chan []models.Update) error {
			return runScopedFixture(servicelog.WithLogger(ctx, daily.Logger()), contextTestToken, []int64{questionTestKey.ChatID}, questionTestUser,
				backend, channels, zap.NewNop(), workspace, "", opts...)
		})
		defer f.stop()
		msg := f.msg("synthetic update payload", nil)
		f.push(msg)
		f.request("synthetic update payload")
		f.expect("sendRichMessage")
		// Reuse the update ID but submit in a separate poll response.
		f.push(msg)
		q := f.ask("single", "fixture button")
		click := f.click(q, 0)
		duplicate := click
		f.updateID++
		duplicate.ID = f.updateID
		f.push(click, duplicate)
		f.ack(click, duplicate)
		f.answered(q, "通过 Telegram 按钮选择了第 1 项。", true, false)
		f.quiet()
		f.stop()

		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		type row struct {
			Msg      string `json:"msg"`
			Update   int64  `json:"update_id"`
			Callback string `json:"callback_id"`
			Stage    string `json:"stage"`
			Outcome  string `json:"outcome"`
			Turn     string `json:"turn_id"`
		}
		rows := make(map[int64][]string)
		for _, path := range paths {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				if line == "" { // The synctest clock can rotate past an empty log file.
					continue
				}
				var event row
				require.NoError(t, json.Unmarshal([]byte(line), &event))
				if event.Msg != "Telegram update" || event.Stage == "ingress" {
					continue
				}
				assert.NotContains(t, line, "synthetic update payload")
				if event.Update == click.ID || event.Update == duplicate.ID {
					assert.Equal(t, click.CallbackQuery.ID, event.Callback)
				}
				if event.Outcome == "turn_started" {
					assert.NotEmpty(t, event.Turn)
				}
				rows[event.Update] = append(rows[event.Update], event.Outcome)
			}
		}
		assert.ElementsMatch(t, []string{"enqueued", "duplicate_update", "dequeued", "turn_started"}, rows[msg.ID])
		assert.ElementsMatch(t, []string{"enqueued", "dequeued", "turn_started"}, rows[click.ID])
		assert.Equal(t, []string{"duplicate_callback"}, rows[duplicate.ID])
	})
}

func TestTelegramFollowUpFileLogKeepsReceivingTurnOnRetransmit(t *testing.T) {
	_, channels := storetest.Open(t, t.TempDir())
	dir, workspace := filepath.Join(t.TempDir(), "log"), t.TempDir()
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	var original, supplement models.Update
	synctest.Test(t, func(t *testing.T) {
		entered, released := make(chan struct{}, 1), make(chan struct{})
		attempts := 0
		backend := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			attempts++
			if attempts != 1 {
				t.Error("supplement started a second model turn")
				return "extra", nil
			}
			entered <- struct{}{}
			select {
			case <-released:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			items, err := conversationtest.TakeFollowUpTexts(ctx)
			assert.NoError(t, err)
			assert.Equal(t, []string{"synthetic supplement"}, items)
			return "synthetic reply", err
		})
		f := startQuestionFixture(t, questionTestKey, backend, func(ctx context.Context, backend conversation.Model, opts []bot.Option, _ <-chan []models.Update) error {
			return runScopedFixture(servicelog.WithLogger(ctx, daily.Logger()), contextTestToken, []int64{questionTestKey.ChatID}, questionTestUser,
				backend, channels, zap.NewNop(), workspace, "", opts...)
		})
		defer f.stop()
		original = f.msg("synthetic original", nil)
		f.push(original)
		select {
		case <-entered:
		case <-f.ctx.Done():
			t.Fatal("model was not entered")
		}
		supplement = f.msg("synthetic supplement", nil)
		f.push(supplement)
		f.push(supplement)
		close(released)
		synctest.Wait()
		f.stop()
		assert.Equal(t, 1, attempts)
	})
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var receivingTurn string
	var outcomes, followUpTurns []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row struct {
				Msg, Stage, Outcome string
				Update              int64  `json:"update_id"`
				Message             int    `json:"message_id"`
				Turn                string `json:"turn_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Msg != "Telegram update" {
				continue
			}
			if row.Update == original.ID && row.Outcome == "turn_started" {
				receivingTurn = row.Turn
			}
			if row.Update == supplement.ID && row.Stage != "ingress" {
				assert.Equal(t, supplement.Message.ID, row.Message)
				outcomes = append(outcomes, row.Outcome)
				if row.Stage == "follow_up" {
					followUpTurns = append(followUpTurns, row.Turn)
				}
			}
		}
	}
	require.NotEmpty(t, receivingTurn)
	assert.Equal(t, []string{"enqueued", "duplicate_update", "selected", "saved"}, outcomes)
	assert.Equal(t, []string{receivingTurn, receivingTurn}, followUpTurns)
}
