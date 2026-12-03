package telegram

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
)

var errFixtureClaim = errors.New("synthetic transient storage failure")

type completionClaimFault struct {
	*sqlite.Store
	failFirstGeneration bool
	claimFailures       int
	generationReads     []int64
	claimScopes         []conversation.ShellJobScope
	claimTimes          []time.Time
}

func (s *completionClaimFault) ShellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	if s.failFirstGeneration && len(s.generationReads) == 0 {
		s.generationReads = append(s.generationReads, -1)
		return 0, errFixtureClaim
	}
	g, err := s.Store.ShellGeneration(ctx, key)
	s.generationReads = append(s.generationReads, g)
	return g, err
}

func (s *completionClaimFault) TakeShellCompletions(ctx context.Context, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	s.claimScopes = append(s.claimScopes, scope)
	s.claimTimes = append(s.claimTimes, time.Now())
	if len(s.claimScopes) <= s.claimFailures {
		return nil, errFixtureClaim
	}
	return s.Store.TakeShellCompletions(ctx, scope, limit)
}

func seedCompletionForRetry(t *testing.T, ctx context.Context, s *sqlite.Store, id string) conversation.ShellJobScope {
	t.Helper()
	key := conversation.Key{ChatID: -31, ThreadID: 42}
	g, err := s.ShellGeneration(ctx, key)
	require.NoError(t, err)
	scope := conversation.ShellJobScope{Key: key, Generation: g}
	if created, err := s.CreateShellJob(ctx, scope, id, ""); err != nil || !created {
		t.Fatalf("create shell record: %t, %v", created, err)
	}
	code := 7
	job := conversation.ShellJob{ID: id, State: conversation.ShellExited, ExitCode: &code}
	if queued, err := s.RecordShellExit(ctx, scope, job); err != nil || !queued {
		t.Fatalf("seed pending event: %t, %v", queued, err)
	}
	return scope
}

type completionRetryResult struct {
	item incoming
	ok   bool
}

func awaitRetryTopicItem(ctx context.Context, q *topicInbox) <-chan completionRetryResult {
	done := make(chan completionRetryResult, 1)
	go func() {
		item, ok := nextTopicItem(ctx, q, false, false, zap.NewNop())
		done <- completionRetryResult{item, ok}
	}()
	return done
}

func TestIdleShellCompletionRetriesTransientFailure(t *testing.T) {
	for _, stage := range []string{"generation", "claim"} {
		t.Run(stage, func(t *testing.T) {
			store := openContextTestStore(t)
			const id = "local-retry-fixture"
			scope := seedCompletionForRetry(t, t.Context(), store, id)
			synctest.Test(t, func(t *testing.T) {
				wrapped := &completionClaimFault{Store: store, failFirstGeneration: stage == "generation"}
				if stage == "claim" {
					wrapped.claimFailures = 1
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				ctx = withTopicShellCompletions(ctx, wrapped, scope.Key)
				start := time.Now()
				got := <-awaitRetryTopicItem(ctx, newTopicInbox())
				if !got.ok || got.item.completion == nil || got.item.completion.scope != scope ||
					got.item.completion.event.ID != id || got.item.completion.event.ExitCode != 7 {
					t.Fatalf("did not recover the idle completion without another signal: %+v (generation reads %v)", got, wrapped.generationReads)
				}
				if len(wrapped.generationReads) != 2 || time.Since(start) != time.Second {
					t.Fatalf("retry state = %v after %s", wrapped.generationReads, time.Since(start))
				}
				if replay, err := store.TakeShellCompletions(ctx, scope, 1); err != nil || len(replay) != 0 {
					t.Fatalf("claimed event still pending: %v, %v", replay, err)
				}
			})
		})
	}
}

func TestShellCompletionBackoffYieldsToInputAndReset(t *testing.T) {
	store := openContextTestStore(t)
	old := seedCompletionForRetry(t, t.Context(), store, "old-event")
	synctest.Test(t, func(t *testing.T) {
		wrapped := &completionClaimFault{Store: store, claimFailures: 100}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = withTopicShellCompletions(ctx, wrapped, old.Key)
		queue := newTopicInbox()
		start := time.Now()
		next := awaitRetryTopicItem(ctx, queue)
		synctest.Wait()
		queue.enqueue(incoming{text: "user input"})
		if got := <-next; !got.ok || got.item.text != "user input" || time.Since(start) != 0 {
			t.Fatalf("queued input did not run during backoff: %+v", got)
		}
		next = awaitRetryTopicItem(ctx, queue)
		for range 5 {
			shellCompletionsIn(ctx).signal()
			synctest.Wait()
		}
		time.Sleep(64 * time.Second)
		synctest.Wait()
		var offsets []time.Duration
		for _, attemptedAt := range wrapped.claimTimes {
			offsets = append(offsets, attemptedAt.Sub(start))
		}
		want := []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 31 * time.Second, 61 * time.Second}
		if !slices.Equal(offsets, want) {
			t.Fatalf("claim offsets = %v, want %v", offsets, want)
		}
		queue.enqueue(incoming{command: commandNew})
		if got := <-next; !got.ok || got.item.command != commandNew || time.Since(start) != 64*time.Second {
			t.Fatalf("reset did not run during backoff: %+v", got)
		}
		if err := store.ResetContext(ctx, old.Key); err != nil {
			t.Fatal(err)
		}
		fresh := seedCompletionForRetry(t, ctx, store, "new-event")
		wrapped.claimFailures = 0
		got := <-awaitRetryTopicItem(ctx, queue)
		if !got.ok || got.item.completion == nil || got.item.completion.scope != fresh || got.item.completion.event.ID != "new-event" {
			t.Fatalf("retry did not use post-reset generation: %+v", got)
		}
		// A successful claim resets the backoff; a canceled wait never claims again.
		wrapped.claimFailures = 100
		before := len(wrapped.claimTimes)
		next = awaitRetryTopicItem(ctx, queue)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		atCancel := len(wrapped.claimTimes)
		if atCancel != before+2 {
			t.Fatalf("success did not reset the next failure's delay: %d new attempts, want two", atCancel-before)
		}
		cancel()
		if got := <-next; got.ok {
			t.Fatalf("worker did not exit: %+v", got)
		}
		time.Sleep(time.Minute)
		if len(wrapped.claimTimes) != atCancel {
			t.Fatal("claim retried after shutdown")
		}
	})
}

func TestEmptyShellCompletionRetryStopsChecking(t *testing.T) {
	store := openContextTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		wrapped := &completionClaimFault{Store: store, claimFailures: 1}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = withTopicShellCompletions(ctx, wrapped, conversation.Key{ChatID: -31, ThreadID: 42})
		next := awaitRetryTopicItem(ctx, newTopicInbox())
		time.Sleep(time.Minute)
		synctest.Wait()
		if n := len(wrapped.claimTimes); n != 2 {
			t.Fatalf("wanted one failed claim and one empty retry, got %d claims", n)
		}
		cancel()
		if got := <-next; got.ok {
			t.Fatalf("empty claim returned a topic item: %+v", got)
		}
	})
}
