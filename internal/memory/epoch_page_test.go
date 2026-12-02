package memory

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type epochPageTestSource struct {
	fakeEpochSource
	pageError error
}

func (s *epochPageTestSource) EpochTurns(ctx context.Context, e conversation.Epoch, after int64, limit int) ([]conversation.StoredTurn, error) {
	rows, err := s.fakeEpochSource.EpochTurns(ctx, e, after, limit)
	if len(rows) == 0 {
		return nil, s.pageError
	}
	return rows, err
}

func TestEpochPageFailureDiagnostic(t *testing.T) {
	const epochID, base, lastTurn, target = int64(9), int64(10), int64(17), int64(21)
	const privateDetail = "synthetic storage detail: /private/history.sqlite3; query parameters; private conversation"
	for _, tc := range []struct {
		name, wantReason string
		pageError        error
		afterFirstPage   bool
	}{
		{name: "first page empty", wantReason: "unexpected_empty_page"},
		{name: "later page empty", wantReason: "unexpected_empty_page", afterFirstPage: true},
		{name: "storage error", wantReason: "query_failed", pageError: errors.New(privateDetail), afterFirstPage: true},
		{name: "deadline", wantReason: "query_timeout", pageError: fmt.Errorf("%s: %w", privateDetail, context.DeadlineExceeded)},
		{name: "canceled", wantReason: "query_canceled", pageError: fmt.Errorf("%s: %w", privateDetail, context.Canceled)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &epochPageTestSource{pageError: tc.pageError}
			src.e = conversation.Epoch{ID: epochID, BaseThroughID: base, CurrentVersion: target, MemoryVersion: base}
			wantAfter, wantReads := base, 1
			if tc.afterFirstPage {
				src.rows = []conversation.StoredTurn{{ID: lastTurn, Turn: conversation.Turn{User: privateDetail}}}
				wantAfter, wantReads = lastTurn, 2
			}
			core, observed := observer.New(zap.ErrorLevel)
			w, err := Open(t.TempDir(), "", src, func(context.Context, int64, int64) error {
				t.Fatal("failed page advanced the memory version")
				return nil
			}, func(context.Context, string, string) (string, error) {
				t.Fatal("failed page reached the summarizer")
				return "", nil
			}, zap.New(core))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			if err := w.queue.Put(binary.LittleEndian.AppendUint64(nil, uint64(epochID))); err != nil {
				t.Fatal(err)
			}
			w.drain(t.Context())
			if src.reads != wantReads {
				t.Fatalf("query count = %d, want %d", src.reads, wantReads)
			}
			files, err := listDir(w.files)
			if err != nil || len(files) != 0 {
				t.Fatalf("failed page wrote memory files: %v, %v", files, err)
			}
			logs := observed.All()
			if len(logs) != 1 || logs[0].Message != "Memory extraction failed" {
				t.Fatalf("expected exactly one extraction error, got %v", logs)
			}
			want := map[string]any{"epoch_id": epochID, "stage": "read_epoch_turns", "reason": tc.wantReason,
				"after_turn_id": wantAfter, "target_version": target}
			// Assert the full field set: no raw error, conversation, or query data.
			if got := logs[0].ContextMap(); !reflect.DeepEqual(got, want) {
				t.Fatalf("fields = %v, want %v", got, want)
			}
		})
	}
}
