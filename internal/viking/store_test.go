package viking

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func mockStore(t *testing.T, fn http.HandlerFunc) *Store {
	t.Helper()
	server := httptest.NewServer(fn)
	t.Cleanup(server.Close)
	s, e := New(server.URL, "fixture")
	require.NoError(t, e)
	t.Cleanup(s.Close)
	return s
}

func TestEntryNameWrapsAfter59(t *testing.T) {
	day := time.Date(2026, 12, 17, 19, 0, 21, 0, time.UTC)
	for _, tc := range []struct {
		n    uint64
		name string
	}{
		{0, "261217-190000.md"},
		{9, "261217-190009.md"},
		{10, "261217-190010.md"},
		{59, "261217-190059.md"},
		{60, "261217-190000.md"},
		{61, "261217-190001.md"},
	} {
		assert.Equal(t, tc.name, entryName(day, tc.n), "sequence %d", tc.n)
	}
}

func TestExistingReadsPaginatedLeavesInSplitOrder(t *testing.T) {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	base := Day(day)
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		uri := q.Get("uri")
		out := map[string]any{"status": "ok"}
		switch r.URL.Path {
		case "/api/v1/fs/stat":
			assert.Equal(t, base, uri)
			out["result"] = map[string]bool{"isDir": true}
		case "/api/v1/fs/ls":
			rows := []map[string]any{}
			if uri == base {
				rows = append(rows, map[string]any{"name": "a.md", "isDir": true}, map[string]any{"name": "b.md", "isDir": false})
			} else if q.Get("offset") == "" {
				rows = append(rows, map[string]any{"name": "a.md_10.md", "isDir": false})
				out["has_more"] = true
			} else {
				assert.Equal(t, "1", q.Get("offset"))
				rows = append(rows, map[string]any{"name": "a.md_2.md", "isDir": false})
			}
			out["result"] = rows
		case "/api/v1/content/read":
			assert.Equal(t, "-1", q.Get("limit"))
			out["result"] = uri
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	got, e := s.Existing(t.Context(), day)
	require.NoError(t, e)
	require.Equal(t, base+"/a.md/a.md_2.md\n\n"+base+"/a.md/a.md_10.md\n\n"+base+"/b.md", got)
}

func TestSummaryCacheStaleFallbackAndDeletion(t *testing.T) {
	var mode, count atomic.Int32
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		switch mode.Load() {
		case 0:
			if r.URL.Path == "/api/v1/fs/ls" {
				_, _ = w.Write([]byte(`{"status":"ok","result":[]}`))
				return
			}
			assert.Equal(t, "/api/v1/content/abstract", r.URL.Path)
			uri := r.URL.Query().Get("uri")
			text := "Summary"
			if uri == Root+"/2602" || uri == Root+"/2603/260329" {
				text += "\n## 使用指引\nRead this"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": text})
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":{"code":"NOT_FOUND","message":"gone"}}`))
		}
	})
	cache := NewCache(t.Context(), s, zap.NewNop())
	t.Cleanup(cache.Close)
	ctx := t.Context()
	now := time.Date(2026, 3, 31, 10, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	require.Empty(t, cache.Snapshot(ctx, now))
	cache.wg.Wait()
	first := cache.Snapshot(ctx, now)
	require.Equal(t, []Summary{
		{Root + "/2602", abstract, "Summary"},
		{Root + "/2603", overview, "# 2603\n\nSummary\n\n## 目录导航"},
		{Root + "/2603/260329", abstract, "Summary"},
		{Root + "/2603/260330", overview, "# 260330\n\nSummary\n\n## 目录导航"},
	}, first)
	now = now.Add(time.Minute)
	assert.Equal(t, first, cache.Snapshot(ctx, now))
	assert.EqualValues(t, 7, count.Load(), "two overviews each need a listing and an abstract")
	now = now.Add(5 * time.Minute)
	mode.Store(1)
	assert.Equal(t, first, cache.Snapshot(ctx, now))
	cache.wg.Wait()
	assert.EqualValues(t, 12, count.Load(), "each refresh part stops at its first failed request")
	mode.Store(2)
	now = now.Add(time.Minute)
	assert.Equal(t, first, cache.Snapshot(ctx, now))
	cache.wg.Wait()
	assert.Empty(t, cache.Snapshot(ctx, now))
	mode.Store(1)
	assert.Empty(t, cache.Snapshot(ctx, now))
}

func TestExistingMissingDayVersusFailedSecondPage(t *testing.T) {
	for _, exists := range []bool{false, true} {
		day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/fs/stat":
				if exists {
					_, _ = w.Write([]byte(`{"status":"ok","result":{"isDir":true}}`))
					return
				}
			case "/api/v1/fs/ls":
				if !exists {
					t.Error("listed a missing directory")
				}
				if r.URL.Query().Get("offset") == "" {
					_, _ = w.Write([]byte(`{"status":"ok","result":[{"name":"saved.md","isDir":false}],"has_more":true}`))
					return
				}
			default:
				t.Errorf("unexpected endpoint: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":{"code":"NOT_FOUND","message":"not found"}}`))
		})
		body, err := s.Existing(t.Context(), day)
		require.Empty(t, body)
		if exists {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestSearchMatchesOVContextDefaults(t *testing.T) {
	for _, tc := range []struct{ name, result, want string }{{"digest", `{"digest":"digest text","rendered":"rendered text"}`, "digest text"}, {"rendered", `{"rendered":"rendered text"}`, "rendered text"}, {"empty", `{"entries":[]}`, "No context found."}, {"failure", "", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			const query = "项目进展 --limit 500"
			s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, "/api/v1/search/search", r.URL.Path)
				var payload map[string]any
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload)) {
					return
				}
				assert.Equal(t, map[string]any{"query": query, "mode": "context", "target_uri": "", "limit": float64(10)}, payload)
				if tc.result == "" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": json.RawMessage(tc.result)})
			})
			got, err := s.Search(t.Context(), query)
			if tc.result == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestPrepareReadUsesStatForFileAndDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		isDir      bool
	}{
		{name: "file", want: "first line\nfull body"},
		{name: "directory with file suffix", want: "# example.md\n\nabstract\n\n## 目录导航", isDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const uri = "viking://resources/notes/example.md"
			var stats, reads atomic.Int32
			s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, uri, r.URL.Query().Get("uri"))
				var result any
				switch r.URL.Path {
				case "/api/v1/fs/stat":
					stats.Add(1)
					result = map[string]bool{"isDir": tc.isDir}
				case "/api/v1/fs/ls":
					assert.True(t, tc.isDir)
					reads.Add(1)
					result = []any{}
				case "/api/v1/content/abstract":
					assert.True(t, tc.isDir)
					reads.Add(1)
					result = "abstract"
				case "/api/v1/content/read":
					assert.False(t, tc.isDir)
					assert.Equal(t, "-1", r.URL.Query().Get("limit"))
					reads.Add(1)
					result = "first line\nfull body"
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": result})
			})
			isDir, read, err := s.PrepareRead(t.Context(), uri)
			require.NoError(t, err)
			require.Equal(t, tc.isDir, isDir)
			require.Zero(t, reads.Load())
			text, err := read()
			require.NoError(t, err)
			require.Equal(t, tc.want, text)
			require.EqualValues(t, 1, stats.Load())
			wantReads := 1
			if tc.isDir {
				wantReads = 2
			}
			require.EqualValues(t, wantReads, reads.Load())
		})
	}
}

func TestSnapshotReadsTodayChildren(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 1, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	today := Day(now)
	const body = "  # Title\n\n## Usage Guide\nkeep full text\n"
	var updated atomic.Bool
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		uri := q.Get("uri")
		out := map[string]any{"status": "ok"}
		switch r.URL.Path {
		case "/api/v1/content/abstract":
			out["result"] = "abstract"
		case "/api/v1/fs/ls":
			if uri != today {
				assert.Contains(t, []string{Root + "/2701", Root + "/2612/261231", today + "/b.md"}, uri)
				out["result"] = []any{}
				break
			}
			if q.Get("offset") == "" {
				out["result"] = []map[string]any{{"name": "b.md", "isDir": true}}
				out["has_more"] = true
			} else {
				assert.Equal(t, "1", q.Get("offset"))
				name := "a"
				if updated.Load() {
					name = "c"
				}
				out["result"] = []map[string]any{{"name": name, "isDir": false}}
			}
		case "/api/v1/content/read":
			assert.Contains(t, []string{today + "/a", today + "/c"}, uri)
			assert.Equal(t, "-1", q.Get("limit"))
			out["result"] = body
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	cache := NewCache(t.Context(), s, zap.NewNop())
	t.Cleanup(cache.Close)
	cache.now = func() time.Time { return now }
	ctx := t.Context()
	want := []Summary{
		{Root + "/2612", "abstract", "abstract"},
		{Root + "/2701", "overview", "# 2701\n\nabstract\n\n## 目录导航"},
		{Root + "/2612/261230", "abstract", "abstract"},
		{Root + "/2612/261231", "overview", "# 261231\n\nabstract\n\n## 目录导航"},
		{today + "/a", "", body},
		{today + "/b.md", "overview", "# b.md\n\nabstract\n\n## 目录导航"},
	}
	require.Empty(t, cache.Snapshot(ctx, now))
	cache.wg.Wait()
	require.Equal(t, want, cache.Snapshot(ctx, now))
	updated.Store(true)
	now = now.Add(4 * time.Minute)
	require.Equal(t, want, cache.Snapshot(ctx, now))
	now = now.Add(time.Minute)
	require.Equal(t, want, cache.Snapshot(ctx, now))
	cache.wg.Wait()
	want[4], want[5] = want[5], Summary{today + "/c", "", body}
	require.Equal(t, want, cache.Snapshot(ctx, now))
}

func TestTodayCacheFallsBackOnlyForListedChildrenOfTheSameType(t *testing.T) {
	var changed atomic.Bool
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	day := Day(now)
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		uri := r.URL.Query().Get("uri")
		var result any
		switch r.URL.Path {
		case "/api/v1/fs/ls":
			if uri != day {
				assert.Equal(t, day+"/b.md", uri)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			rows := []map[string]any{{"name": "a.md", "isDir": false}, {"name": "b.md", "isDir": changed.Load()}}
			if !changed.Load() {
				rows = append(rows, map[string]any{"name": "removed.md", "isDir": false})
			} else {
				rows = append(rows, map[string]any{"name": "new.md", "isDir": false})
			}
			result = rows
		case "/api/v1/content/read":
			if changed.Load() && uri != day+"/new.md" {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			result = "text: " + uri
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": result})
	})
	cache := NewCache(t.Context(), s, zap.NewNop())
	t.Cleanup(cache.Close)
	cache.now = func() time.Time { return now }
	key := summaryKey{day, dayChildren}
	first := cache.refresh(t.Context(), key, snapshotPart{})
	require.Len(t, first.notes, 3)
	changed.Store(true)
	now = now.Add(5 * time.Minute)
	next := cache.refresh(t.Context(), key, first)
	require.Equal(t, now.Add(retryDelay), next.next)
	require.Equal(t, []Summary{{day + "/a.md", "", "text: " + day + "/a.md"}, {day + "/new.md", "", "text: " + day + "/new.md"}}, next.notes)
}

func TestAsyncSnapshotDoesNotWaitForRemote(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var listings atomic.Int32
	day := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/fs/ls" {
			if r.URL.Query().Get("uri") != Day(day) {
				_, _ = w.Write([]byte(`{"status":"ok","result":[]}`))
				return
			}
			listings.Add(1)
			once.Do(func() { close(entered) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok","result":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","result":"summary"}`))
	})
	cache := NewCache(t.Context(), s, zap.NewNop())
	t.Cleanup(cache.Close)
	cache.now = func() time.Time { return day }
	turn, cancel := context.WithCancel(t.Context())
	defer cancel()
	cold := make(chan []Summary, 1)
	go func() { cold <- cache.Snapshot(turn, day) }()
	select {
	case got := <-cold:
		require.Empty(t, got)
	case <-time.After(2 * time.Second):
		t.Fatal("chat waited for remote read")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh not started")
	}
	cancel()
	for range 4 {
		require.Empty(t, cache.Snapshot(t.Context(), day))
	}
	close(release)
	cache.wg.Wait()
	require.Len(t, cache.Snapshot(t.Context(), day), 4)
	require.EqualValues(t, 1, listings.Load())
}

func TestTimedOutChildDoesNotStarveTail(t *testing.T) {
	day := "viking://test/day"
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("uri") == day+"/0" {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","result":"healthy"}`))
	})
	core, logs := observer.New(zap.WarnLevel)
	cache := NewCache(t.Context(), s, zap.New(core))
	defer cache.Close()
	cache.timeout = 300 * time.Millisecond
	children := make([]cachedChild, 5)
	for i := range children {
		children[i].source = entry{day + "/" + strconv.Itoa(i), false}
	}
	old := Summary{day + "/0", "", "previous"}
	children[0].note = old
	cache.readChildren(t.Context(), children)
	require.Equal(t, old, children[0].note)
	require.Equal(t, Summary{day + "/4", "", "healthy"}, children[4].note)
	timed := logs.FilterMessage("Viking memory refresh timed out").All()
	require.Len(t, timed, 1)
	fields := timed[0].ContextMap()
	require.Equal(t, day+"/0", fields["uri"])
	require.Equal(t, "read", fields["stage"])
	require.Contains(t, fields, "elapsed")
	require.Contains(t, fields, "timeout")
}
