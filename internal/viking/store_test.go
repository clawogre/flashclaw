package viking

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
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
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": "Summary\n## 目录导航\n- day\n## 使用指引\nRead this"})
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":{"code":"NOT_FOUND","message":"gone"}}`))
		}
	})
	cache := NewCache(s, zap.NewNop())
	ctx := t.Context()
	now := time.Date(2026, 3, 31, 10, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	first := cache.Snapshot(ctx, now)
	require.Len(t, first, 4)
	assert.Equal(t, Root+"/2602", first[0].URI)
	assert.Equal(t, Root+"/2603/260329", first[2].URI)
	assert.Equal(t, Root+"/2603/260330", first[3].URI)
	for _, v := range first {
		assert.Equal(t, "Summary\n## 目录导航\n- day", v.Text)
	}
	now = now.Add(time.Minute)
	assert.Equal(t, first, cache.Snapshot(ctx, now))
	assert.EqualValues(t, 5, count.Load())
	now = now.Add(5 * time.Minute)
	mode.Store(1)
	assert.Equal(t, first, cache.Snapshot(ctx, now))
	assert.EqualValues(t, 10, count.Load())
	mode.Store(2)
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
		name, endpoint string
		isDir          bool
	}{
		{name: "file", endpoint: "/api/v1/content/read"},
		{name: "directory with file suffix", endpoint: "/api/v1/content/overview", isDir: true},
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
				case tc.endpoint:
					reads.Add(1)
					result = "resource text"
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
			require.Equal(t, "resource text", text)
			require.EqualValues(t, 1, stats.Load())
			require.EqualValues(t, 1, reads.Load())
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
		case "/api/v1/content/overview":
			out["result"] = "overview"
		case "/api/v1/fs/ls":
			assert.Equal(t, today, uri)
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
	cache := NewCache(s, zap.NewNop())
	cache.now = func() time.Time { return now }
	ctx := t.Context()
	want := []Summary{{Root + "/2612", "abstract", "abstract"}, {Root + "/2701", "overview", "overview"}, {Root + "/2612/261230", "abstract", "abstract"}, {Root + "/2612/261231", "overview", "overview"}, {today + "/a", "", body}, {today + "/b.md", "overview", "overview"}}
	require.Equal(t, want, cache.Snapshot(ctx, now))
	updated.Store(true)
	now = now.Add(4 * time.Minute)
	require.Equal(t, want, cache.Snapshot(ctx, now))
	now = now.Add(time.Minute)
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
			rows := []map[string]any{{"name": "a.md", "isDir": false}, {"name": "b.md", "isDir": changed.Load()}}
			if !changed.Load() {
				rows = append(rows, map[string]any{"name": "removed.md", "isDir": false})
			} else {
				rows = append(rows, map[string]any{"name": "new.md", "isDir": false})
			}
			result = rows
		case "/api/v1/content/read", "/api/v1/content/overview":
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
	cache := NewCache(s, zap.NewNop())
	cache.now = func() time.Time { return now }
	key := summaryKey{day, dayChildren}
	require.Len(t, cache.load(t.Context(), key), 3)
	changed.Store(true)
	now = now.Add(5 * time.Minute)
	require.Equal(t, []Summary{{day + "/a.md", "", "text: " + day + "/a.md"}, {day + "/new.md", "", "text: " + day + "/new.md"}}, cache.load(t.Context(), key))
}
