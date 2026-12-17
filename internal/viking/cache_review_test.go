package viking

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	ov "github.com/volcengine/OpenViking/sdk/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type cacheTransport func(*http.Request) (*http.Response, error)

func (f cacheTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func cacheFixture(t *testing.T, fn cacheTransport) (*Cache, *observer.ObservedLogs) {
	t.Helper()
	client, err := ov.NewClient(ov.Config{BaseURL: "https://fixture.invalid", HTTPClient: &http.Client{Transport: fn}})
	require.NoError(t, err)
	core, logs := observer.New(zap.WarnLevel)
	cache := NewCache(t.Context(), &Store{client}, zap.New(core))
	t.Cleanup(cache.Close)
	return cache, logs
}

func cachedReply(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestCacheRefreshBoundaries(t *testing.T) {
	t.Run("slow pages have separate deadlines; failed later page keeps membership", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var stall atomic.Bool
			c, logs := cacheFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/v1/fs/ls" {
					return cachedReply(200, `{"status":"ok","result":"healthy"}`)
				}
				offset := r.URL.Query().Get("offset")
				delay := 30 * time.Second
				if offset != "" && stall.Load() {
					delay = time.Minute
				}
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				if offset == "" {
					return cachedReply(200, `{"status":"ok","result":[{"name":"a","isDir":false}],"has_more":true}`)
				}
				return cachedReply(200, `{"status":"ok","result":[{"name":"b","isDir":false}]}`)
			})
			key := summaryKey{Day(time.Now()), dayChildren}
			first := c.refresh(t.Context(), key, snapshotPart{})
			require.Equal(t, []Summary{{key.uri + "/a", "", "healthy"}, {key.uri + "/b", "", "healthy"}}, first.notes)
			time.Sleep(cacheTTL)
			stall.Store(true)
			next := c.refresh(t.Context(), key, first)
			require.Equal(t, first.notes, next.notes)
			require.Equal(t, time.Now().Add(retryDelay), next.next)
			events := logs.FilterMessage("Viking memory refresh timed out").All()
			require.Len(t, events, 1)
			fields := events[0].ContextMap()
			require.EqualValues(t, 1, fields["offset"])
			require.Equal(t, "client", fields["timeout_source"])
			require.Equal(t, "list", fields["stage"])
		})
	})
	t.Run("late prior-day turn leaves current refresh running", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var listings atomic.Int32
			today := time.Date(2027, 1, 1, 0, 0, 0, 0, time.FixedZone("workspace", 8*3600))
			c, _ := cacheFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/v1/fs/ls" {
					return cachedReply(200, `{"status":"ok","result":"summary"}`)
				}
				if r.URL.Query().Get("uri") != Day(today) {
					return cachedReply(200, `{"status":"ok","result":[]}`)
				}
				if listings.Add(1) == 1 {
					close(entered)
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return cachedReply(200, `{"status":"ok","result":[]}`)
			})
			c.now = func() time.Time { return today.UTC() }
			require.Empty(t, c.Snapshot(t.Context(), today))
			<-entered
			require.Empty(t, c.Snapshot(t.Context(), today.Add(-time.Second)))
			synctest.Wait()
			require.Equal(t, Day(today), c.day)
			require.EqualValues(t, 1, listings.Load())
			close(release)
			c.wg.Wait()
			require.Len(t, c.Snapshot(t.Context(), today), 4)
			require.Contains(t, c.entries, summaryKey{Day(today), dayChildren})
		})
	})
	t.Run("failed child retries without refreshing siblings or listing; upstream status is logged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var lists, good, flaky atomic.Int32
			c, logs := cacheFixture(t, func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/api/v1/fs/ls":
					lists.Add(1)
					return cachedReply(200, `{"status":"ok","result":[{"name":"a","isDir":false},{"name":"b","isDir":false}]}`)
				case strings.HasSuffix(r.URL.Query().Get("uri"), "/a"):
					good.Add(1)
				default:
					if flaky.Add(1) == 1 {
						return cachedReply(504, "upstream private fixture")
					}
				}
				return cachedReply(200, `{"status":"ok","result":"healthy"}`)
			})
			key := summaryKey{Day(time.Now()), dayChildren}
			first := c.refresh(t.Context(), key, snapshotPart{})
			require.Len(t, first.notes, 1)
			time.Sleep(retryDelay)
			second := c.refresh(t.Context(), key, first)
			require.Len(t, second.notes, 2)
			require.EqualValues(t, 1, lists.Load())
			require.EqualValues(t, 1, good.Load())
			require.EqualValues(t, 2, flaky.Load())
			require.Equal(t, first.listNext, second.listNext)
			require.Equal(t, first.children[0].next, second.children[0].next)
			events := logs.FilterMessage("Viking memory refresh timed out").All()
			require.Len(t, events, 1)
			fields := events[0].ContextMap()
			require.EqualValues(t, 504, fields["http_status"])
			require.Equal(t, "upstream", fields["timeout_source"])
			require.NotContains(t, fields, "error")
			require.NotContains(t, events[0].Message, "private fixture")
		})
	})
}
