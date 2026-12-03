package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type turnTestModel func(context.Context, []conversation.Message) (string, error)

func (f turnTestModel) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	return f(ctx, messages)
}

func TestReplyPreservesSQLiteInputOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, answer, trigger string
		cancel, failBegin     bool
		wantErr               error
	}{
		{name: "blank answer", answer: " \t "},
		{name: "canceled before accepting answer", answer: "late answer", cancel: true, wantErr: context.Canceled},
		{name: "finish writes no rows", answer: "generated answer", wantErr: conversation.ErrHistory,
			trigger: "CREATE TRIGGER fail_finish BEFORE UPDATE OF assistant_text ON turns BEGIN SELECT RAISE(IGNORE); END"},
		{name: "begin writes no rows", failBegin: true, wantErr: conversation.ErrHistory,
			trigger: "CREATE TRIGGER fail_begin BEFORE INSERT ON turns BEGIN SELECT RAISE(IGNORE); END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			if tc.trigger != "" {
				if _, err := store.conn.ExecContext(t.Context(), tc.trigger); err != nil {
					t.Fatal(err)
				}
			}
			key := conversation.Key{ChatID: -20, ThreadID: 5}
			input := conversation.Turn{User: "question"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			model := turnTestModel(func(context.Context, []conversation.Message) (string, error) {
				if tc.failBegin {
					t.Fatal("model called after initial write failure")
				}
				checkNewestTurns(t, store, key, 10, input)
				if tc.cancel {
					cancel()
				}
				return tc.answer, nil
			})
			reply, err := conversation.New(model, store, key).Reply(ctx, " question ")
			if reply != "" || err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("reply=%q, err=%v, want %v", reply, err, tc.wantErr)
			}
			if tc.failBegin {
				require.ErrorIs(t, err, sql.ErrNoRows, "begin did not detect missing row: %v", err)
				checkNewestTurns(t, store, key, 10)
			} else {
				checkNewestTurns(t, store, key, 10, input)
			}
		})
	}
}
