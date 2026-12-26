package feishu

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/tools"
)

func inboxTimer(in incoming, threadID int) tickerWake {
	return tickerWake{mapping: feishuMapping{
		Scope: scopeFor(fixtureConfig, in),
		Key:   conversation.Key{ThreadID: threadID},
	}}
}

func TestInboxTimerFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		first := incoming{chat: "oc_private", id: "first", text: "start", privateAuthorized: true}
		next := incoming{chat: first.chat, id: "next", text: "follow-up", privateAuthorized: true}
		other := incoming{chat: "oc_other", id: first.id, privateAuthorized: true}
		wake := inboxTimer(first, -1)
		startWait := make(chan struct{})
		timerStarted := make(chan struct{})
		finishTimer := make(chan struct{})
		var order []string
		var otherHandled bool
		q := newInbox(ctx, fixtureConfig, func(ctx context.Context, in incoming) {
			if in == other {
				otherHandled = true
				return
			}
			order = append(order, in.id)
			if in == first {
				select {
				case <-startWait:
				case <-ctx.Done():
					return
				}
				ctx = ctx.(queuedTurnContext).withTurnInput(ctx, wake.mapping.Scope, turnInputOptions{})
				got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":1}`)
				assert.JSONEq(t, `{"reason":"follow_up"}`, got.Output)
				batch, err := conversationtest.TakeFollowUpTexts(ctx)
				assert.NoError(t, err)
				assert.Equal(t, []string{next.text}, batch)
			}
		})
		q.handleTimer = func(ctx context.Context, got tickerWake) {
			assert.Equal(t, wake, got)
			turn, ok := ctx.(queuedTurnContext)
			if assert.True(t, ok) {
				assert.Equal(t, wake.mapping.Scope, turn.scope)
			}
			order = append(order, "timer")
			close(timerStarted)
			select {
			case <-finishTimer:
			case <-ctx.Done():
			}
		}
		defer q.close()

		require.NoError(t, q.submit(ctx, first))
		synctest.Wait()
		require.True(t, q.tryAdmitTimer(ctx, wake))
		require.True(t, q.tryAdmitTimer(ctx, wake))
		require.False(t, q.tryAdmitTimer(ctx, inboxTimer(first, -2)))
		require.False(t, q.tryAdmitTimer(ctx, inboxTimer(other, -1)))
		require.NoError(t, q.submit(ctx, next))
		require.NoError(t, q.submit(ctx, next))
		require.NoError(t, q.submit(ctx, other))
		synctest.Wait()
		assert.True(t, otherHandled)
		assert.Equal(t, []string{"first"}, order)
		assert.Len(t, q.lanes[wake.mapping.Scope].arrived, 1)
		assert.Equal(t, 3, q.pending)

		close(startWait)
		<-timerStarted
		synctest.Wait()
		assert.Equal(t, []string{"first", "timer"}, order)
		require.True(t, q.tryAdmitTimer(ctx, wake))
		close(finishTimer)
		q.workers.Wait()
		assert.Equal(t, []string{"first", "timer"}, order)
		assert.Len(t, q.seen, 3)
		assert.Zero(t, q.pending)
		assert.Empty(t, q.lanes)
	})
}

func TestInboxTimerCapacity(t *testing.T) {
	for _, limit := range []string{"per chat", "global", "active chats"} {
		t.Run(limit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				release := make(chan struct{})
				block := func(ctx context.Context) {
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				first := incoming{chat: "oc_first"}
				wake := inboxTimer(first, -1)
				q := newInbox(ctx, fixtureConfig, func(ctx context.Context, _ incoming) { block(ctx) })
				q.handleTimer = func(ctx context.Context, _ tickerWake) { block(ctx) }
				defer q.close()
				require.True(t, q.tryAdmitTimer(ctx, wake))
				synctest.Wait()

				chats, perChat := 1, maxPerChat
				switch limit {
				case "global":
					chats = maxPending / maxPerChat
				case "active chats":
					chats, perChat = maxActiveChats, 1
				}
				for i := range chats {
					chat := first.chat
					if i > 0 {
						chat = fmt.Sprintf("oc_chat%d", i)
					}
					for j := range perChat {
						if i != 0 || j != 0 {
							require.NoError(t, q.submit(ctx, incoming{chat: chat, id: fmt.Sprint(j)}))
						}
					}
				}
				synctest.Wait()
				assert.Equal(t, chats*perChat, q.pending)
				retry := inboxTimer(incoming{chat: "oc_retry"}, -2)
				if limit == "per chat" {
					// The full lane already has a wake. Fill a second lane with text
					// to exercise capacity rejection independently of mapping conflicts.
					for j := range maxPerChat {
						require.NoError(t, q.submit(ctx, incoming{chat: retry.mapping.Scope.ChatID, id: fmt.Sprint(j)}))
					}
					synctest.Wait()
				}
				require.False(t, q.tryAdmitTimer(ctx, retry))
				require.True(t, q.tryAdmitTimer(ctx, wake))
				close(release)
				q.workers.Wait()
				assert.Zero(t, q.pending)
				require.True(t, q.tryAdmitTimer(ctx, retry))
				q.close()
				assert.False(t, q.tryAdmitTimer(ctx, retry))
				assert.Zero(t, q.pending)
				assert.Empty(t, q.lanes)
			})
		})
	}
}

func TestInboxTimerAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		group := incoming{chat: "oc_group", group: true, id: "first"}
		wake := inboxTimer(group, -1)
		release := make(chan struct{})
		q := newInbox(ctx, fixtureConfig, func(ctx context.Context, _ incoming) {
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		defer q.close()
		require.False(t, q.tryAdmitTimer(ctx, wake))
		var handled []tickerWake
		q.handleTimer = func(_ context.Context, wake tickerWake) { handled = append(handled, wake) }

		for _, invalid := range []func(*feishuMapping){
			func(m *feishuMapping) { m.Scope.AppID = "cli_other" },
			func(m *feishuMapping) { m.Scope.UserOpenID = "ou_other" },
			func(m *feishuMapping) { m.Scope.ChatKind = "other" },
			func(m *feishuMapping) { m.Scope.ChatID = "oc_" },
			func(m *feishuMapping) { m.Scope.ChatID = "oc_unlisted" },
			func(m *feishuMapping) { m.Key.ChatID = 1 },
			func(m *feishuMapping) { m.Key.ThreadID = 0 },
		} {
			bad := wake
			invalid(&bad.mapping)
			assert.False(t, q.tryAdmitTimer(ctx, bad))
		}
		assert.False(t, q.tryAdmitTimer(ctx, tickerWake{}))
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		assert.False(t, q.tryAdmitTimer(canceled, wake))
		q.mu.Lock()
		accepted := q.tryAdmitTimer(ctx, wake)
		q.mu.Unlock()
		require.False(t, accepted)

		require.NoError(t, q.submit(ctx, group))
		synctest.Wait()
		require.True(t, q.tryAdmitTimer(ctx, wake))
		q.mu.Lock()
		q.cfg.GroupChatIDs = nil
		q.mu.Unlock()
		require.False(t, q.tryAdmitTimer(ctx, wake))
		close(release)
		q.workers.Wait()
		assert.Empty(t, handled)
		assert.Zero(t, q.pending)

		q.cfg.GroupChatIDs = fixtureConfig.GroupChatIDs
		require.True(t, q.tryAdmitTimer(ctx, wake))
		q.workers.Wait()
		assert.Equal(t, []tickerWake{wake}, handled)
	})
}

func TestInboxTimerShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		active := inboxTimer(incoming{chat: "oc_active"}, -1)
		message := incoming{chat: "oc_waiting", id: "first"}
		queued := inboxTimer(message, -2)
		var handled []tickerWake
		q := newInbox(ctx, fixtureConfig, func(ctx context.Context, _ incoming) { <-ctx.Done() })
		q.handleTimer = func(ctx context.Context, wake tickerWake) {
			handled = append(handled, wake)
			<-ctx.Done()
		}
		defer q.close()

		discovery, done := context.WithCancel(ctx)
		defer done()
		require.True(t, q.tryAdmitTimer(discovery, active))
		done()
		synctest.Wait()
		assert.Equal(t, []tickerWake{active}, handled)
		require.NoError(t, q.submit(ctx, message))
		synctest.Wait()
		require.True(t, q.tryAdmitTimer(ctx, queued))
		activeLane, queuedLane := q.lanes[active.mapping.Scope], q.lanes[queued.mapping.Scope]
		require.NotNil(t, activeLane)
		require.NotNil(t, queuedLane)
		q.close()
		assert.Equal(t, []tickerWake{active}, handled)
		assert.Nil(t, activeLane.timer)
		assert.Nil(t, queuedLane.timer)
		assert.Zero(t, q.pending)
		assert.Empty(t, q.lanes)
		assert.False(t, q.tryAdmitTimer(ctx, active))
	})
}

func TestResetCancelsWorkAndJoinsBeforeDispatch(t *testing.T) {
	scope := incoming{chat: "oc_private", id: "om_active", text: "active", privateAuthorized: true}
	started := make(chan struct{})
	stopping := make(chan struct{})
	exit := make(chan struct{})
	handled := make(chan string, 4)
	q := newInbox(t.Context(), fixtureConfig, func(ctx context.Context, in incoming) {
		if in.id == scope.id {
			close(started)
			<-ctx.Done()
			close(stopping)
			<-exit
			return
		}
		handled <- in.id
	})
	defer q.close()
	require.NoError(t, q.submit(t.Context(), scope))
	<-started
	submit := func(id, text string, command chatcommands.Name) {
		in := scope
		in.id = id
		in.text = text
		in.command = command
		require.NoError(t, q.submit(t.Context(), in))
	}
	submit("om_stale", "stale", "")
	submit("om_reset", "/new", chatcommands.New)
	<-stopping
	submit("om_new", "new input", "")
	assert.Empty(t, handled)
	close(exit)
	q.workers.Wait()
	close(handled)
	var got []string
	for id := range handled {
		got = append(got, id)
	}
	assert.Equal(t, []string{"om_reset", "om_new"}, got)
}

func TestWaitingInputBypassesScheduledWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		first := incoming{chat: "oc_private", id: "initial", text: "initial", privateAuthorized: true}
		wake := inboxTimer(first, -1)
		var order []string
		q := newInbox(ctx, fixtureConfig, func(ctx context.Context, in incoming) {
			order = append(order, in.id)
			if in != first {
				return
			}
			turn := ctx.(queuedTurnContext)
			ctx = turn.withTurnInput(ctx, turn.scope, turnInputOptions{})
			result := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":30}`)
			assert.JSONEq(t, `{"reason":"follow_up"}`, result.Output)
			batch, err := conversationtest.TakeFollowUpTexts(ctx)
			assert.NoError(t, err)
			assert.Equal(t, []string{"one", "two"}, batch)
		})
		defer q.close()
		q.handleTimer = func(context.Context, tickerWake) { order = append(order, "timer") }
		q.handleShell = func(context.Context, feishuMapping) { order = append(order, "shell") }
		require.NoError(t, q.submit(ctx, first))
		synctest.Wait()
		require.True(t, q.tryAdmitTimer(ctx, wake))
		require.True(t, q.tryAdmitShellCompletion(ctx, wake.mapping))
		synctest.Wait()
		// Snapshot consecutive admissions under the same lock so the expected
		// single batch does not depend on which goroutine the scheduler picks.
		q.mu.Lock()
		for _, text := range []string{"one", "two"} {
			in := first
			in.id, in.text = text, text
			q.enqueue(wake.mapping.Scope, laneWork{message: in})
		}
		q.mu.Unlock()
		q.workers.Wait()
		assert.Equal(t, []string{"initial", "timer", "shell"}, order)
		assert.Zero(t, q.pending)
	})
}
