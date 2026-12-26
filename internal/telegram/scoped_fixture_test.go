package telegram

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/vision"
)

// contextTestOptions supplies bot ID 100 in the synthetic getMe response.
const contextTestBotID = 100

func bindTestTopic(t testing.TB, channels *sqlite.Channels, userID int64, key conversation.Key) *sqlite.ChannelSession {
	t.Helper()
	session, err := bindTopic(t.Context(), channels, contextTestBotID, userID, map[int64]bool{key.ChatID: true}, key, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
}

func openTestTopic(t testing.TB, key conversation.Key) *sqlite.ChannelSession {
	t.Helper()
	_, channels := storetest.Open(t, t.TempDir())
	return storetest.Bind(t, channels, topicIdentity(contextTestBotID, 42, key), key)
}

func lookupTestTopic(ctx context.Context, database *sqlite.Store, userID int64, key conversation.Key) (sqlite.Scope, error) {
	return database.Lookup(ctx, topicIdentity(contextTestBotID, userID, key), authorizeTopics(contextTestBotID, userID, map[int64]bool{key.ChatID: true}))
}

func serve(ctx context.Context, b *bot.Bot, k conversation.Key, queue *topicInbox, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, media *mediaTransport, issued *questionMessages) {
	serveSession(ctx, b, k, queue, model, history, conversation.New(model, history, k), logger, media, issued)
}

type testLane struct {
	*sqlite.ChannelSession
	database *sqlite.Store
	scope    sqlite.Scope
}

func openTestLane(t testing.TB, key conversation.Key) testLane {
	t.Helper()
	database, channels := storetest.Open(t, t.TempDir())
	return bindTestLane(t, database, channels, key)
}

func bindTestLane(t testing.TB, database *sqlite.Store, channels *sqlite.Channels, key conversation.Key) testLane {
	t.Helper()
	identity := topicIdentity(contextTestBotID, 42, key)
	lane := storetest.Bind(t, channels, identity, key)
	scope, err := database.Lookup(t.Context(), identity, func(_ context.Context, candidate sqlite.Identity) error {
		if candidate != identity {
			return sqlite.ErrNotFound
		}
		return nil
	})
	require.NoError(t, err)
	return testLane{ChannelSession: lane, database: database, scope: scope}
}

func (l testLane) fire(t testing.TB, ctx context.Context, at time.Time, limit, want int) {
	t.Helper()
	n, err := l.database.FireTickers(ctx, l.scope, at, limit)
	require.NoError(t, err)
	require.Equal(t, want, n)
}

func (l testLane) seedTimerTurn(t testing.TB, name, description string, at time.Time) *tickerNotice {
	t.Helper()
	require.NoError(t, l.History.SetTicker(t.Context(), l.Key, conversation.Ticker{
		Name: name, Description: description, IntervalMinutes: 5, NextAt: at,
	}))
	l.fire(t, t.Context(), at, 1, 1)
	return &tickerNotice{}
}

type countingTestImages struct {
	vision.Storage
	mu    sync.Mutex
	reads map[string]int
}

func countTestImages(storage vision.Storage) *countingTestImages {
	return &countingTestImages{Storage: storage, reads: make(map[string]int)}
}

func (s *countingTestImages) Get(ctx context.Context, id string) (vision.Image, error) {
	img, err := s.Storage.Get(ctx, id)
	if err == nil {
		s.mu.Lock()
		s.reads[id]++
		s.mu.Unlock()
	}
	return img, err
}

func (s *countingTestImages) readCount(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[id]
}

// withoutEmptyImageIDs gives text-only messages a consistent representation for comparisons.
func withoutEmptyImageIDs(messages []conversation.Message) []conversation.Message {
	result := slices.Clone(messages)
	for i := range result {
		if len(result[i].ImageIDs) == 0 {
			result[i].ImageIDs = nil
		}
	}
	return result
}

// A synthetic model has no HTTP transport, so commit its timer dispatch here.
func prepareTestTimerRequest(ctx context.Context, messages []conversation.Message) ([]conversation.Message, error) {
	if !conversation.HasTickerFirstRequestGate(ctx) {
		return messages, nil
	}
	messages = slices.Clone(messages)
	encode := func() ([]byte, error) { return json.Marshal(messages) }
	_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 }, func(inputs []string) {
		for _, input := range inputs {
			messages = append(messages, conversation.Message{Role: "user", Content: input})
		}
	}, encode, encode)
	if err != nil {
		return nil, err
	}
	_, release, err := conversation.DispatchModelRequest(ctx)
	if err != nil {
		return nil, err
	}
	release()
	return messages, nil
}

type testTimerModel struct{ modelFunc }

func (m testTimerModel) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	messages, err := prepareTestTimerRequest(ctx, messages)
	if err != nil {
		return "", err
	}
	return m.modelFunc(ctx, messages)
}

func (t *topicTickers) start(notice *tickerNotice) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reportEvent(notice, notice.event.Announced)
}
