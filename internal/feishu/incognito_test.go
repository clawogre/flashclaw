package feishu

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestFeishuIncognitoCommandAndCallback(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "prompts"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prompts", "DEFAULT.md"), []byte("ordinary default"), 0600))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	db, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer db.Close()
	channels := sqlite.NewChannels(db, sqlite.MediaRoots{Images: root}, sqlite.WithIncognitoPrompts(dir))
	in, ok := accept(fixtureConfig, questionTextEvent(t, false, "oc_private", "om_incognito", "", "/new 无痕"))
	require.True(t, ok)
	require.True(t, in.incognito)
	require.Equal(t, chatcommands.New, in.command)
	var card string
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), telemetry: Telemetry{ModelMenus: new(commandModelSource)}, menus: newCommandMenus(fixtureConfig, func(_ context.Context, _ incoming, _, content string) (string, error) {
		card = content
		return "om_selection", nil
	})}
	session, key, closeSession, err := b.bindSession(ctx, scopeFor(fixtureConfig, in), false)
	require.NoError(t, err)
	defer closeSession()
	require.NoError(t, b.serveCommand(ctx, in, key, session))
	require.Contains(t, card, "☐ DEFAULT.md")
	require.Contains(t, card, "当前模型（跟随全局默认）：fixture/default\\n思考档位：default")
	menu, err := b.scoped.History.IncognitoMenu(ctx, key)
	require.NoError(t, err)
	_, _, err = b.scoped.History.SessionPrompt(ctx, key)
	require.ErrorIs(t, err, conversation.ErrPromptSelectionPending)
	buttons := promptmenu.Buttons(menu, 0)
	require.Len(t, buttons, 2)
	data := map[string]any{"incognito": buttons[1].Data}
	other := actionEvent(testQuestionCard{chat: "oc_other", id: "om_selection"}, data)
	require.Nil(t, b.handleIncognitoCallback(ctx, other).Card)
	click := actionEvent(testQuestionCard{chat: in.chat, id: "om_selection"}, data)
	require.NotNil(t, b.handleIncognitoCallback(ctx, click).Card)
	prompt, overridden, err := b.scoped.History.SessionPrompt(ctx, key)
	require.NoError(t, err)
	assert.True(t, overridden)
	assert.Empty(t, prompt, "zero selections must not inherit any built-in prompt")
	assert.NotNil(t, b.handleIncognitoCallback(ctx, click).Toast)
}

func TestFeishuIncognitoSelectionWaitSurvivesShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, "prompts"), 0700))
		db, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
		require.NoError(t, err)
		defer db.Close()
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer root.Close()
		channels := sqlite.NewChannels(db, sqlite.MediaRoots{Images: root}, sqlite.WithIncognitoPrompts(dir))
		b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
			t.Error("a model request started before selection")
			return "", nil
		})}
		evt := questionTextEvent(t, false, "oc_private", "om_pending", "", "keep this input")
		in, ok := accept(b.cfg, evt)
		require.True(t, ok)
		scope := scopeFor(b.cfg, in)
		bound, err := channels.Bind(ctx, feishuIdentity(scope), nil, conversation.Key{}, b.model, b.authorizeIdentity, false)
		require.NoError(t, err)
		require.NoError(t, bound.History.ResetIncognito(ctx, bound.Key, 0))
		require.NoError(t, bound.Close())

		intake, stop := context.WithCancel(ctx)
		defer stop()
		work, _, observe, closeService := conversation.ServiceShutdown(intake)
		defer closeService()
		q, closeInbox := b.startInboxWithIntake(work, intake, observe)
		defer closeInbox()
		require.NoError(t, b.receiver(q)(ctx, evt))
		synctest.Wait() // The worker is blocked awaiting selection, not in the model.
		stop()
		observe()
		q.workers.Wait()
		rows, err := q.journal(scope).Load(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, in.id, rows[0].NativeKey)
		candidates, err := channels.RestartCandidates(ctx, feishuIdentity(scope), b.authorizeIdentity)
		require.NoError(t, err)
		assert.Empty(t, candidates, "a queued input must not create a model restart marker")
	})
}

func TestFeishuIncognitoAdmissionReplaysBeforeFollowingInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	channels := testChannels(t)
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()}
	started := make(chan struct{})
	release := make(chan struct{})
	q := newInbox(ctx, b.cfg, func(_ context.Context, in incoming) {
		if in.id == "om_oldwork" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	defer q.close()
	defer close(release)
	q.journal = func(scope feishuScope) sqlite.PendingInbox {
		return channels.PendingInbox(feishuIdentity(scope), b.authorizeIdentity)
	}
	for _, item := range []struct{ id, text string }{{"om_oldwork", "old worker"}, {"om_switch", "/new 无痕"}, {"om_after", "A"}} {
		evt := questionTextEvent(t, false, "oc_private", item.id, "", item.text)
		_, accepted := accept(b.cfg, evt)
		require.True(t, accepted, "invalid fixture event %s", item.id)
		require.NoError(t, b.receiver(q)(ctx, evt))
		if item.id == "om_oldwork" {
			receive(t, started)
		}
	}
	scope := scopeFor(b.cfg, incoming{chat: "oc_private"})
	rows, err := q.journal(scope).Load(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	first, ok := restorePendingInput(b.cfg, scope, rows[0])
	require.True(t, ok)
	require.True(t, first.incognito)
	second, ok := restorePendingInput(b.cfg, scope, rows[1])
	require.True(t, ok)
	require.Equal(t, "A", second.text)
}

func TestFeishuIncognitoAdmissionFailureNotifiesAndRecovers(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	_, channels := storetest.Open(t, dir)
	restoreWrites := storetest.RejectIncognitoResetWrites(t, dir)
	var notices []string
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), notice: func(_ context.Context, in incoming, content string) error {
		assert.Equal(t, "oc_private", in.chat)
		assert.JSONEq(t, plainPost(promptmenu.AdmissionRejected), content)
		notices = append(notices, in.id)
		return nil
	}}
	dispatched := make(chan incoming, 5)
	q := newInbox(ctx, b.cfg, func(_ context.Context, in incoming) { dispatched <- in })
	defer q.close()
	q.journal = func(scope feishuScope) sqlite.PendingInbox {
		return channels.PendingInbox(feishuIdentity(scope), b.authorizeIdentity)
	}
	receiveEvent := b.receiver(q)
	send := func(id, text string) {
		t.Helper()
		evt := questionTextEvent(t, false, "oc_private", id, "", text)
		_, accepted := accept(b.cfg, evt)
		require.True(t, accepted)
		require.NoError(t, receiveEvent(ctx, evt))
	}
	send("om_failedreset", "/new 无痕")
	restoreWrites()
	send("om_unsaveda", "A")
	send("om_unsavedb", "B")
	q.workers.Wait()
	require.Empty(t, dispatched)
	assert.Equal(t, []string{"om_failedreset", "om_unsaveda", "om_unsavedb"}, notices)
	scope := scopeFor(b.cfg, incoming{chat: "oc_private"})
	rows, err := q.journal(scope).Load(ctx)
	require.NoError(t, err)
	require.Empty(t, rows)

	send("om_retry", "/new 无痕")
	send("om_resenta", "resent A")
	q.workers.Wait()
	require.Len(t, dispatched, 2)
	require.True(t, (<-dispatched).incognito)
	require.Equal(t, "resent A", (<-dispatched).text)
	assert.Len(t, notices, 3)
}
