//go:build unix

package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func shellFixtureArgs(t *testing.T, command string) string {
	t.Helper()
	args, err := json.Marshal(tools.ShellArgs{Command: command, Description: "Run an isolated fixture"})
	require.NoError(t, err)
	return string(args)
}

func offeredShell(ctx context.Context) bool {
	bound := tools.ForTurn(ctx, nil)
	return bound != nil && slices.ContainsFunc(bound.Definitions(), func(def tools.Definition) bool { return def.Name == "exec_command" })
}

func TestFeishuTextShellExecution(t *testing.T) {
	t.Setenv("FLASHCLAW_SESSION_ID", "inherited-spoof")
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			ctx, logger := t.Context(), zap.NewNop()
			_, channels := storetest.Open(t, t.TempDir())

			evt := fixtureEvent(t)
			if kind == "group" {
				fixtureGroup(evt.Event.Message)
			}
			in, ok := accept(fixtureConfig, evt)
			require.True(t, ok)
			workspace := t.TempDir()
			jobs := new(sqlite.ChannelJobs)
			executor := tools.NewScopedBackgroundShells(ctx, jobs, nil, true, workspace, logger, nil)
			t.Cleanup(executor.Close)
			var requests int
			var shellSessionID string
			var replies []incoming
			b := bot{cfg: fixtureConfig, storage: channels, scopedJobs: jobs, logger: logger, scopedShells: executor,
				model: modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
					requests++
					require.True(t, offeredShell(modelCtx))
					bound := tools.ForTurn(modelCtx, nil)
					args := shellFixtureArgs(t, `printf 'fixture stdout'; printf 'fixture stderr' >&2; exit 7`)
					assert.JSONEq(t, `{"exit_code":7,"stdout":"fixture stdout","stderr":"fixture stderr","truncated":false}`, bound.Execute(modelCtx, "exec_command", args).Output)
					args = shellFixtureArgs(t, `printf '%s' "$FLASHCLAW_SESSION_ID"`)
					var got struct {
						Stdout string `json:"stdout"`
					}
					output := bound.Execute(modelCtx, "exec_command", args).Output
					require.NoError(t, json.Unmarshal([]byte(output), &got))
					require.True(t, generatedid.Valid(generatedid.Session, got.Stdout), output)
					shellSessionID = got.Stdout
					return "verified", nil
				}),
				reply: func(_ context.Context, target incoming, _ string) error {
					replies = append(replies, target)
					return nil
				},
			}
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			evt.Event.Sender.SenderId.OpenId = new("ou_other")
			denied, ok := accept(fixtureConfig, evt)
			require.False(t, ok)
			b.turn(ctx, denied)
			if kind == "group" {
				evt.Event.Sender.SenderId.OpenId = new(fixtureConfig.UserOpenID)
				evt.Event.Message.ChatId = new("oc_unlisted")
				denied, ok := accept(fixtureConfig, evt)
				require.False(t, ok)
				b.turn(ctx, denied)
			}
			assert.Zero(t, requests)
			b.turn(ctx, in)
			assert.Equal(t, 1, requests)
			assert.Equal(t, []incoming{in}, replies)
			lane := bindFeishuFixture(t, channels, scopeFor(fixtureConfig, in))
			persisted, err := lane.History.SessionID(ctx, lane.Key)
			require.NoError(t, err)
			assert.Equal(t, persisted, shellSessionID)
			assert.Equal(t, "inherited-spoof", os.Getenv("FLASHCLAW_SESSION_ID"))
		})
	}
}

func TestFeishuShellHandoffAfterQuotedTimerFollowUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	logger := zap.NewNop()
	ctx = tools.WithShellHandoffDelayForTest(ctx, 0)
	_, channels := storetest.Open(t, t.TempDir())
	jobs := new(sqlite.ChannelJobs)
	executor := tools.NewScopedBackgroundShells(ctx, jobs, nil, true, t.TempDir(), logger, nil)
	t.Cleanup(executor.Close)
	in, ok := accept(fixtureConfig, fixtureEvent(t))
	require.True(t, ok)
	scope := scopeFor(fixtureConfig, in)
	followUp := in
	followUp.id, followUp.text, followUp.quotedTimer = "om_next", "quoted timer fixture", true
	l := &lane{waiting: []laneWork{{message: followUp}}}
	queued := queuedTurnContext{Context: ctx, inbox: &inbox{pending: 1}, lane: l, scope: scope}
	var started conversation.ShellJob
	b := bot{cfg: fixtureConfig, storage: channels, logger: logger, scopedJobs: jobs, scopedShells: executor,
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			batch, err := conversationtest.TakeFollowUpTexts(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{followUp.text}, batch)
			set := tools.ForTurn(ctx, nil)
			output := set.Execute(ctx, "exec_command", shellFixtureArgs(t, "exec sleep 30")).Output
			require.NoError(t, json.Unmarshal([]byte(output), &started))
			require.NotEmpty(t, started.ID, output)
			require.Equal(t, conversation.ShellRunning, started.State)
			return "handed off", nil
		}),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	b.turn(queued, in)
	require.NotEmpty(t, started.ID)
	session := bindFeishuFixture(t, channels, scope)
	job, err := jobs.ReadShellJob(ctx, conversation.ShellJobScope{Key: session.Key}, started.ID)
	require.NoError(t, err)
	require.Equal(t, conversation.ShellRunning, job.State)
}

func TestFeishuShellQueryRecoversAfterRestartWithoutExecution(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			const (
				oldID      = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
				leftoverID = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
				otherID    = "CCCCCCCCCCCCCCCCCCCCCCCCCC"
				telegramID = "DDDDDDDDDDDDDDDDDDDDDDDDDD"
				missing    = `{"error":"shell job not found in this session"}`
			)
			ctx, logger := t.Context(), zap.NewNop()
			evt := fixtureEvent(t)
			if kind == "group" {
				fixtureGroup(evt.Event.Message)
			}
			in, ok := accept(fixtureConfig, evt)
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			dir := t.TempDir()
			previous, previousChannels, closePrevious := openTestStore(t, dir)
			session := bindFeishuFixture(t, previousChannels, scope)
			native := resolveFixtureScope(t, previous, scope)
			require.NoError(t, previous.StartJob(ctx, native, 0, oldID, ""))
			require.NoError(t, session.History.ResetContext(ctx, session.Key))
			generation, err := session.History.ShellGeneration(ctx, session.Key)
			require.NoError(t, err)
			require.Positive(t, generation)
			require.NoError(t, previous.StartJob(ctx, native, generation, leftoverID, ""))
			otherScope := scopeFor(fixtureConfig, incoming{chat: "oc_other"})
			other := resolveFixtureScope(t, previous, otherScope)
			require.NoError(t, previous.StartJob(ctx, other, 0, otherID, ""))
			telegramIdentity := storetest.TelegramIdentity(conversation.Key{ChatID: 44})
			telegram, err := previous.Resolve(ctx, telegramIdentity, nil, allowFixtureIdentity)
			require.NoError(t, err)
			require.NoError(t, previous.StartJob(ctx, telegram, 0, telegramID, ""))
			closePrevious()

			store, channels, closeStore := openTestStore(t, dir)
			defer closeStore()
			native = resolveFixtureScope(t, store, scope)
			other = resolveFixtureScope(t, store, otherScope)
			telegram, err = store.Lookup(ctx, telegramIdentity, allowFixtureIdentity)
			require.NoError(t, err)
			workspace := t.TempDir()
			jobs := new(sqlite.ChannelJobs)
			executor := tools.NewScopedBackgroundShells(ctx, jobs, nil, true, workspace, logger, nil)
			t.Cleanup(executor.Close)
			var replies int
			b := bot{cfg: fixtureConfig, storage: channels, scopedJobs: jobs, logger: logger, scopedShells: executor,
				model: modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
					bound := tools.ForTurn(modelCtx, nil)
					require.NotNil(t, bound)
					query := func(id string) string {
						return bound.Execute(modelCtx, "query_command", `{"id":"`+id+`"}`).Output
					}
					for _, id := range []string{oldID, otherID, telegramID} {
						assert.JSONEq(t, missing, query(id))
					}
					var job conversation.ShellJob
					require.NoError(t, json.Unmarshal([]byte(query(leftoverID)), &job))
					assert.Equal(t, leftoverID, job.ID)
					assert.Equal(t, conversation.ShellInterruptedRestart, job.State)
					return "checked", nil
				}),
				reply: func(_ context.Context, target incoming, _ string) error {
					replies++
					assert.Equal(t, in, target)
					return nil
				},
			}
			b.turn(ctx, in)
			require.Equal(t, 1, replies)
			assertFixtureJobState(t, store, native, leftoverID, conversation.ShellInterruptedRestart)
			assertFixtureJobState(t, store, other, otherID, conversation.ShellRunning)
			assertFixtureJobState(t, store, telegram, telegramID, conversation.ShellRunning)
		})
	}
}

func TestFeishuShellHandoffRetainsOriginalProcessAndScope(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) { checkFeishuShellHandoff(t, kind) })
	}
}

func checkFeishuShellHandoff(t *testing.T, kind string) {
	t.Helper()
	ctx, logger := t.Context(), zap.NewNop()
	ctx = tools.WithShellHandoffDelayForTest(ctx, 100*time.Millisecond)
	ctx = tools.WithShellQueryWaitForTest(ctx, 10*time.Millisecond)
	_, channels := storetest.Open(t, t.TempDir())

	workspace := t.TempDir()
	jobs := new(sqlite.ChannelJobs)
	executor := tools.NewScopedBackgroundShells(ctx, jobs, nil, true, workspace, logger, nil)
	t.Cleanup(executor.Close)
	evt := fixtureEvent(t)
	if kind == "group" {
		fixtureGroup(evt.Event.Message)
	}
	in, ok := accept(fixtureConfig, evt)
	require.True(t, ok)
	scope := scopeFor(fixtureConfig, in)
	session := bindFeishuFixture(t, channels, scope)
	jobs.Bind(session)
	key := session.Key
	other := scope
	other.ChatID, other.ChatKind = "oc_other", "p2p"
	otherSession := bindFeishuFixture(t, channels, other)
	jobs.Bind(otherSession)
	otherKey := otherSession.Key
	b := bot{cfg: fixtureConfig, logger: logger, scoped: session, scopedShells: executor}
	assert.False(t, offeredShell(b.bindScopedShellExecution(ctx, key, other)))
	assert.False(t, offeredShell(b.bindScopedShellExecution(ctx, conversation.Key{ChatID: 44}, scope)))

	// Keep the original command alive through handoff without depending on its
	// exact startup time. If restarted, the end-to-end marker contains two lines.
	const command = `printf 'start\n' >> start-marker; while [[ ! -f release-marker ]]; do sleep 0.05; done; printf 'fixture done'`
	boundCtx := b.bindScopedShellExecution(ctx, key, scope)
	require.True(t, offeredShell(boundCtx))
	var started conversation.ShellJob
	var original int64
	model := modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
		original = conversation.PersistedToolTurn(modelCtx, key)
		require.Positive(t, original)
		round, err := conversation.RecordToolRound(modelCtx, "", []conversation.ToolCall{{ID: "fixture", Name: "exec_command", Arguments: shellFixtureArgs(t, command)}})
		require.NoError(t, err)
		launch := tools.ForTurn(modelCtx, nil).Execute(modelCtx, "exec_command", shellFixtureArgs(t, command)).Output
		require.NoError(t, json.Unmarshal([]byte(launch), &started))
		require.NotEmpty(t, started.ID, launch)
		assert.Equal(t, conversation.ShellRunning, started.State)
		require.NoError(t, round(0, launch))
		return "fixture started", nil
	})
	_, err := conversation.New(model, session.History, key).ReplyWithInput(boundCtx, conversation.UserInput{Text: "Run the background fixture"})
	require.NoError(t, err)
	owned := conversation.ShellJobScope{Key: key}
	got, err := jobs.ReadShellJob(ctx, owned, started.ID)
	require.NoError(t, err)
	assert.Equal(t, conversation.ShellRunning, got.State)
	for _, foreign := range []conversation.ShellJobScope{
		{Key: otherKey}, {Key: key, Generation: 1}, {ChatID: 44},
	} {
		_, err := jobs.ReadShellJob(ctx, foreign, started.ID)
		assert.ErrorIs(t, err, conversation.ErrShellJobNotFound)
	}
	queryCtx := b.prepareShellQuery(ctx, key, scope)(ctx)
	query := tools.ForTurn(queryCtx, nil)
	require.NotNil(t, query)
	assert.False(t, offeredShell(queryCtx))
	args, err := json.Marshal(map[string]string{"id": started.ID})
	require.NoError(t, err)
	read := func() conversation.ShellJob {
		t.Helper()
		var job conversation.ShellJob
		output := query.Execute(queryCtx, "query_command", string(args)).Output
		require.NoError(t, json.Unmarshal([]byte(output), &job))
		require.Equal(t, started.ID, job.ID, output)
		return job
	}
	assert.Equal(t, conversation.ShellRunning, read().State)
	otherBot := b
	otherBot.scoped = otherSession
	otherCtx := otherBot.prepareShellQuery(ctx, otherKey, other)(ctx)
	otherQuery := tools.ForTurn(otherCtx, nil)
	require.NotNil(t, otherQuery)
	const notFound = `{"error":"shell job not found in this session"}`
	assert.JSONEq(t, notFound, otherQuery.Execute(otherCtx, "query_command", string(args)).Output)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release-marker"), []byte{}, 0o600))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		job, err := jobs.ReadShellJob(ctx, owned, started.ID)
		assert.NoError(c, err)
		assert.Equal(c, conversation.ShellExited, job.State)
		assert.Equal(c, "fixture done", job.Stdout)
	}, 5*time.Second, 20*time.Millisecond)
	finished := read()
	assert.Equal(t, conversation.ShellExited, finished.State)
	assert.Equal(t, "fixture done", finished.Stdout)
	require.NotNil(t, finished.ExitCode)
	assert.Zero(t, *finished.ExitCode)
	completionRow, events, err := session.History.ClaimShellExits(ctx, owned, 0, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, started.ID, events[0].ID)
	require.NotEqual(t, original, completionRow)
	gotOrigin, err := session.History.ClaimedShellOrigin(ctx, owned, started.ID)
	require.NoError(t, err)
	assert.Equal(t, original, gotOrigin)
	require.NoError(t, session.History.ResetContext(ctx, key))
	assert.JSONEq(t, notFound, query.Execute(queryCtx, "query_command", string(args)).Output)
	starts, err := os.ReadFile(filepath.Join(workspace, "start-marker"))
	require.NoError(t, err)
	assert.Equal(t, "start\n", string(starts))
}

func TestFeishuShellExecutionRechecksAccessAndGeneration(t *testing.T) {
	for _, change := range []string{"revoke", "reset", "cancel"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, channels := storetest.Open(t, t.TempDir())
			logger := zap.NewNop()

			in, ok := accept(fixtureConfig, fixtureEvent(t))
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			cfg := fixtureConfig
			b := bot{cfg: cfg, logger: logger}
			authorize := func(ctx context.Context, identity sqlite.Identity) error { return b.authorizeIdentity(ctx, identity) }
			session, err := channels.Bind(ctx, feishuIdentity(scope), nil, conversation.Key{}, nil, authorize, false)
			require.NoError(t, err)
			defer session.Close()
			b.scoped = session
			key := session.Key
			workspace := t.TempDir()
			jobs := new(sqlite.ChannelJobs)
			executor := tools.NewScopedBackgroundShells(ctx, jobs, nil, true, workspace, logger, nil)
			t.Cleanup(executor.Close)
			jobs.Bind(session)
			b.scopedShells = executor
			observed := tools.WithActivitySink(ctx, func(name, _ string) {
				require.Equal(t, "exec_command", name)
				switch change {
				case "revoke":
					b.cfg.UserOpenID = "ou_other"
				case "reset":
					require.NoError(t, session.History.ResetContext(ctx, key))
				case "cancel":
					cancel()
				}
			})
			boundCtx := b.bindScopedShellExecution(observed, key, scope)
			require.True(t, offeredShell(boundCtx))
			bound := tools.ForTurn(session.Session.WithSessionID(boundCtx), nil)
			result := bound.Execute(boundCtx, "exec_command", shellFixtureArgs(t, `printf 'should not run' > marker`))
			assert.Contains(t, result.Output, `"error":`)
			assert.NoFileExists(t, filepath.Join(workspace, "marker"))
		})
	}
}

func assertFixtureJobState(t *testing.T, store *sqlite.Store, scope sqlite.Scope, id string, want conversation.ShellJobState) {
	t.Helper()
	job, err := store.ReadJob(t.Context(), scope, id)
	require.NoError(t, err)
	assert.Equal(t, want, job.State)
}

func TestFeishuQueryShellWakesForLaneInput(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, channels := storetest.Open(t, t.TempDir())
	first := incoming{chat: "oc_private", id: "om_initial", text: "start", privateAuthorized: true}
	scope := scopeFor(fixtureConfig, first)
	session := bindFeishuFixture(t, channels, scope)
	jobs := new(sqlite.ChannelJobs)
	jobs.Bind(session)
	workspace := t.TempDir()
	executor := tools.NewScopedBackgroundShells(tools.WithShellHandoffDelayForTest(ctx, 100*time.Millisecond),
		jobs, nil, true, workspace, zap.NewNop(), nil)
	t.Cleanup(executor.Close)
	b := bot{cfg: fixtureConfig, logger: zap.NewNop(), scoped: session, scopedShells: executor}
	launchCtx := session.Session.WithSessionID(b.bindScopedShellExecution(ctx, session.Key, scope))
	start := tools.ForTurn(launchCtx, nil).Execute(launchCtx, "exec_command",
		shellFixtureArgs(t, "printf fixture; while [[ ! -f release ]]; do sleep .01; done"))
	var job conversation.ShellJob
	require.NoError(t, json.Unmarshal([]byte(start.Output), &job))
	require.Equal(t, conversation.ShellRunning, job.State)
	require.Eventually(t, func() bool {
		got, err := jobs.ReadShellJob(ctx, conversation.ShellJobScope{Key: session.Key}, job.ID)
		return err == nil && got.Stdout == "fixture"
	}, 2*time.Second, 10*time.Millisecond)

	startQuery, nextQuery := make(chan struct{}), make(chan struct{})
	queryReady, lookupStarted := make(chan struct{}), make(chan struct{})
	results := make(chan string, 2)
	followUps := make(chan []string, 2)
	handled := make(chan string, 4)
	q := newInbox(ctx, fixtureConfig, func(turnCtx context.Context, in incoming) {
		if in.id != first.id {
			handled <- in.id
			return
		}
		turn := turnCtx.(queuedTurnContext)
		modelCtx := b.prepareShellQuery(turnCtx, session.Key, scope)(turnCtx)
		modelCtx = turn.withTurnInput(modelCtx, scope, turnInputOptions{
			inspectFile: func(ctx context.Context, in incoming) incoming {
				close(lookupStarted)
				<-ctx.Done()
				return in
			},
		})
		close(queryReady)
		for _, signal := range []<-chan struct{}{startQuery, nextQuery} {
			select {
			case <-signal:
			case <-turnCtx.Done():
				return
			}
			output := tools.ForTurn(modelCtx, nil).Execute(modelCtx, "query_command", `{"id":"`+job.ID+`"}`).Output
			batch, err := conversationtest.TakeFollowUpTexts(modelCtx)
			assert.NoError(t, err)
			followUps <- batch
			results <- output
		}
	})
	defer q.close()
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check := func(want []string) {
		t.Helper()
		select {
		case output := <-results:
			var got conversation.ShellJob
			require.NoError(t, json.Unmarshal([]byte(output), &got))
			require.Equal(t, job.ID, got.ID)
			require.Equal(t, conversation.ShellRunning, got.State)
			require.Equal(t, "fixture", got.Stdout)
			require.Nil(t, got.ExitCode)
			require.Equal(t, want, <-followUps)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.NoError(t, q.submit(ctx, first))
	await(queryReady)
	require.NoError(t, q.submit(ctx, incoming{chat: first.chat, id: "om_queued", text: "prequeued", privateAuthorized: true}))
	close(startQuery)
	check([]string{"prequeued"})

	close(nextQuery)
	require.NoError(t, q.submit(ctx, incoming{chat: "oc_other", id: "om_other", text: "unrelated", privateAuthorized: true}))
	file := incoming{chat: first.chat, id: "om_quote", text: "quote", fileParent: "om_file", privateAuthorized: true}
	require.True(t, file.pendingFileCheck())
	require.NoError(t, q.submit(ctx, file))
	await(lookupStarted)
	require.NoError(t, q.submit(ctx, incoming{chat: first.chat, id: "om_blocked", text: "behind quote", privateAuthorized: true}))
	select {
	case got := <-results:
		t.Fatalf("ineligible lane input woke query: %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	require.NoError(t, q.submit(ctx, incoming{chat: first.chat, id: "om_command", command: "/new", privateAuthorized: true}))
	check(nil)
	q.workers.Wait()
	close(handled)
	var remaining []string
	for id := range handled {
		remaining = append(remaining, id)
	}
	require.ElementsMatch(t, []string{"om_other", "om_quote", "om_blocked", "om_command"}, remaining)
}

func TestFeishuQueryShellLeavesLaneWorkForCheckpoints(t *testing.T) {
	const (
		queryTimeout = 200 * time.Millisecond
		textDeadline = 5 * time.Second
	)
	for _, tc := range []struct {
		name  string
		quote bool
		exit  bool
		text  bool
		media bool
	}{
		{name: "exit during quote verification", quote: true, exit: true},
		{name: "exit with pending toggle", exit: true},
		{name: "timeout with pending toggle only"},
		{name: "text arrives behind pending toggle", text: true},
		{name: "media blocks text behind pending toggle", media: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("BASH_ENV", "")
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			_, channels := storetest.Open(t, t.TempDir())
			first := incoming{chat: "oc_private", id: "om_initial", text: "start", privateAuthorized: true}
			scope := scopeFor(fixtureConfig, first)
			session := bindFeishuFixture(t, channels, scope)
			jobs := new(sqlite.ChannelJobs)
			jobs.Bind(session)
			workspace := t.TempDir()
			lifetime := tools.WithShellHandoffDelayForTest(ctx, 100*time.Millisecond)
			switch {
			case tc.text:
				lifetime = tools.WithShellQueryWaitForTest(lifetime, textDeadline)
			case !tc.exit:
				lifetime = tools.WithShellQueryWaitForTest(lifetime, queryTimeout)
			}
			executor := tools.NewScopedBackgroundShells(lifetime, jobs, nil, true, workspace, zap.NewNop(), nil)
			defer executor.Close()
			b := bot{cfg: fixtureConfig, logger: zap.NewNop(), scoped: session, scopedShells: executor}
			launchCtx := session.Session.WithSessionID(b.bindScopedShellExecution(ctx, session.Key, scope))
			start := tools.ForTurn(launchCtx, nil).Execute(launchCtx, "exec_command",
				shellFixtureArgs(t, "while [[ ! -f release ]]; do sleep .01; done"))
			var job conversation.ShellJob
			require.NoError(t, json.Unmarshal([]byte(start.Output), &job))
			require.Equal(t, conversation.ShellRunning, job.State)

			startQuery, observing, continueTurn := make(chan struct{}), make(chan struct{}), make(chan struct{})
			lookupStarted := make(chan struct{}, 2)
			patchStarted, releasePatch := make(chan struct{}, 2), make(chan struct{})
			result := make(chan string, 1)
			var handled []string
			q := newInbox(ctx, fixtureConfig, func(turnCtx context.Context, in incoming) {
				if in.id != first.id {
					handled = append(handled, in.id)
					return
				}
				turn := turnCtx.(queuedTurnContext)
				modelCtx := b.prepareShellQuery(turn, session.Key, scope)(turn)
				var querying bool
				modelCtx = turn.withTurnInput(modelCtx, scope, turnInputOptions{
					claimed: func() bool {
						if querying {
							querying = false
							close(observing)
						}
						return true
					},
					inspectFile: func(lookupCtx context.Context, in incoming) incoming {
						lookupStarted <- struct{}{}
						select {
						case <-continueTurn:
							in.fileParent = "" // The quoted parent is an ordinary message.
						case <-lookupCtx.Done():
						}
						return in
					},
				})
				select {
				case <-startQuery:
				case <-turn.Done():
					return
				}
				if tc.quote {
					batch, err := conversationtest.TakeFollowUpTexts(modelCtx)
					assert.NoError(t, err)
					assert.Empty(t, batch)
					select {
					case <-lookupStarted:
					case <-turn.Done():
						return
					}
				}
				querying = true
				started := time.Now()
				output := tools.ForTurn(modelCtx, nil).Execute(modelCtx, "query_command", `{"id":"`+job.ID+`"}`).Output
				if !tc.exit && !tc.text {
					assert.GreaterOrEqual(t, time.Since(started), queryTimeout)
				}
				result <- output
				select {
				case <-continueTurn:
				case <-turn.Done():
					return
				}
				if tc.quote {
					for deadline := time.Now().Add(time.Second); ; {
						batch, err := conversationtest.TakeFollowUpTexts(modelCtx)
						assert.NoError(t, err)
						if len(batch) != 0 {
							assert.Equal(t, []string{"quote", "correction"}, batch)
							break
						}
						if time.Now().After(deadline) {
							t.Error("ordinary checkpoints did not return the quote and correction")
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
					batch, err := conversationtest.TakeFollowUpTexts(modelCtx)
					assert.NoError(t, err)
					assert.Empty(t, batch)
				}
			})
			defer q.close()
			if tc.quote {
				require.NoError(t, q.submit(ctx, first))
				require.NoError(t, q.submit(ctx, incoming{chat: first.chat, id: "om_quote", text: "quote",
					fileParent: "om_parent", privateAuthorized: true}))
			} else {
				card := &question{id: "ask_test", message: "om_card", scope: scope,
					spec: tools.TelegramQuestion{Text: "Choose", Mode: tools.QuestionMulti,
						Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}}
				qs := newQuestions(fixtureConfig, nil, func(patchCtx context.Context, id, content string) error {
					assert.Equal(t, card.message, id)
					assert.Contains(t, content, "✓ Beta")
					patchStarted <- struct{}{}
					select {
					case <-releasePatch:
						handled = append(handled, "patched")
						return nil
					case <-patchCtx.Done():
						return patchCtx.Err()
					}
				}, zap.NewNop())
				q.questions = qs
				require.NoError(t, q.submit(ctx, first))
				// The running turn presents this card after the initiating text
				// was admitted. Earlier text is not an answer to a future card.
				qs.mu.Lock()
				qs.active[scope.ChatID] = card
				qs.mu.Unlock()
				displayed := testQuestionCard{chat: first.chat, id: card.message, content: questionContent(card, 0, 0, false)}
				require.True(t, qs.accept(ctx, q, actionEvent(displayed, questionChoices(t, displayed.content)["2"])))
			}
			correction := incoming{chat: first.chat, id: "om_correction", text: "correction", privateAuthorized: true}
			wantHandled := []string{"patched"}
			switch {
			case tc.quote:
				require.NoError(t, q.submit(ctx, correction))
			case tc.media:
				require.NoError(t, q.submit(ctx, incoming{chat: first.chat, id: "om_image", image: true, privateAuthorized: true}))
				require.NoError(t, q.submit(ctx, correction))
				wantHandled = append(wantHandled, "om_image", correction.id)
			case tc.text:
				// Clear the click's notification so the parked observer needs a new one.
				q.mu.Lock()
				arrived := q.lanes[scope].arrived
				q.mu.Unlock()
				select {
				case <-arrived:
				default:
					t.Fatal("click did not notify the lane")
				}
			}
			close(startQuery)
			select {
			case <-observing:
			case <-patchStarted:
				t.Fatal("query attempted to edit the card")
			case <-ctx.Done():
				t.Fatal("query did not reach the queue observer")
			}
			if tc.text {
				require.NoError(t, q.submit(ctx, correction))
				wantHandled = append(wantHandled, correction.id)
			}
			if tc.exit {
				require.NoError(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0o600))
			}
			select {
			case output := <-result:
				var got conversation.ShellJob
				require.NoError(t, json.Unmarshal([]byte(output), &got))
				require.Equal(t, job.ID, got.ID)
				if tc.exit {
					assert.Equal(t, conversation.ShellExited, got.State)
				} else {
					assert.Equal(t, conversation.ShellRunning, got.State)
				}
			case <-patchStarted:
				t.Fatal("query attempted to edit the card")
			case <-time.After(2 * time.Second):
				t.Fatal("query did not return promptly")
			}
			assert.Empty(t, patchStarted)
			close(continueTurn)
			if !tc.quote {
				select {
				case <-patchStarted:
					close(releasePatch)
				case <-ctx.Done():
					t.Fatal("lane did not process the pending click")
				}
			}
			q.workers.Wait()
			if tc.quote {
				assert.Empty(t, handled)
				assert.Empty(t, lookupStarted)
			} else {
				assert.Equal(t, wantHandled, handled)
				assert.Empty(t, patchStarted)
			}
		})
	}
}
