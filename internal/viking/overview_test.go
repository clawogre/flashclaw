package viking

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestOverviewComposition(t *testing.T) {
	const uri = Root + "/2612/261217"
	long := strings.Repeat("🧠", 99)
	childAbstract := strings.Repeat("字", 101) + "\n\n第二段"
	for _, count := range []int{0, 100, 102} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var lists, previews, laterPages atomic.Int32
			s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				target := q.Get("uri")
				out := map[string]any{"status": "ok"}
				switch r.URL.Path {
				case "/api/v1/fs/ls":
					assert.Equal(t, uri, target, "do not list grandchildren")
					lists.Add(1)
					assert.NotEqual(t, "true", q.Get("recursive"))
					start, end := 0, min(50, count)
					if q.Get("offset") != "" {
						assert.Equal(t, "50", q.Get("offset"))
						start, end = 50, count
					}
					rows := make([]map[string]any, 0, end-start)
					for i := start; i < end; i++ {
						rows = append(rows, map[string]any{"name": fmt.Sprintf("%03d.md", i), "isDir": i == 1})
					}
					out["result"], out["has_more"] = rows, end < count
				case "/api/v1/content/abstract":
					if target == uri {
						out["result"] = "原始 Abstract"
					} else {
						assert.Equal(t, uri+"/001.md", target)
						out["result"] = childAbstract
					}
				case "/api/v1/content/read":
					assert.NotContains(t, []string{uri + "/001.md", uri + "/100.md", uri + "/101.md"}, target)
					assert.Equal(t, "16", q.Get("limit"))
					if q.Get("offset") == "16" {
						assert.Equal(t, uri+"/002.md", target)
						laterPages.Add(1)
						out["result"] = "\n# 深处第一行\n第二行不显示"
					} else {
						assert.Equal(t, "0", q.Get("offset"))
						previews.Add(1)
						switch target {
						case uri + "/000.md":
							out["result"] = "\r\n \t\r\n" + long + "甲乙\r\n第二行不显示"
						case uri + "/002.md":
							out["result"] = strings.Repeat("\n", 16)
						default:
							out["result"] = "# 文件标题\n第二行不显示"
						}
					}
				default:
					t.Errorf("unexpected overview endpoint: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(out)
			})
			got, err := s.readOverview(t.Context(), uri+"/")
			require.NoError(t, err)
			const header = "# 261217\n\n原始 Abstract\n\n## 目录导航"
			if count == 0 {
				require.Equal(t, header, got)
				require.EqualValues(t, 1, lists.Load())
				require.Zero(t, previews.Load())
				return
			}
			assert.True(t, strings.HasPrefix(got, header+"\n\n- [000.md]("+uri+"/000.md)："+long+"甲\n"))
			assert.Contains(t, got, "- [001.md]("+uri+"/001.md)："+strings.ReplaceAll(childAbstract, "\n", "\n  ")+"\n")
			assert.Contains(t, got, "- [002.md]("+uri+"/002.md)：# 深处第一行\n")
			assert.Equal(t, 100, strings.Count(got, "\n- ["))
			assert.NotContains(t, got, "第二行不显示")
			assert.NotContains(t, got, "使用指引")
			assert.NotContains(t, got, "100.md")
			if count > 100 {
				assert.True(t, strings.HasSuffix(got, "\n\n另有 2 条条目。"))
			} else {
				assert.NotContains(t, got, "另有")
			}
			assert.EqualValues(t, 2, lists.Load())
			assert.EqualValues(t, 99, previews.Load())
			assert.EqualValues(t, 1, laterPages.Load())
		})
	}
	t.Run("one failed preview is visible and retried alone", testOverviewPreviewRetry)
	t.Run("blank and oversize preview limits leave full reads alone", testOverviewPreviewLimits)
}

func testOverviewPreviewRetry(t *testing.T) {
	const uri = Root + "/2612/261217"
	var list, parent, a, b atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"status": "ok"}
		q := r.URL.Query()
		path := q.Get("uri")
		switch {
		case r.URL.Path == "/api/v1/fs/ls" && path == uri:
			list.Add(1)
			out["result"] = []map[string]any{{"name": "a.md", "isDir": false}, {"name": "b.md", "isDir": false}}
		case r.URL.Path == "/api/v1/content/abstract" && path == uri:
			parent.Add(1)
			out["result"] = "parent summary"
		case r.URL.Path == "/api/v1/content/read" && path == uri+"/a.md":
			a.Add(1)
			out["result"] = "healthy A"
		case r.URL.Path == "/api/v1/content/read" && path == uri+"/b.md":
			b.Add(1)
			if fail.Load() {
				http.Error(w, "private upstream message", http.StatusGatewayTimeout)
				return
			}
			out["result"] = "recovered B"
		default:
			t.Errorf("unexpected overview request %s %s", r.URL.Path, path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	ctx := t.Context()
	key := summaryKey{uri, overview}
	cache := NewCache(ctx, s, zap.NewNop())
	t.Cleanup(cache.Close)
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	const unavailable = "- [b.md](" + uri + "/b.md)：预览暂未读到"
	interactive, err := s.readOverview(ctx, uri)
	require.NoError(t, err)
	assert.Contains(t, interactive, "healthy A")
	assert.Contains(t, interactive, unavailable)
	assert.NotContains(t, interactive, "private upstream message")
	first := cache.refresh(ctx, key, snapshotPart{})
	require.Len(t, first.notes, 1)
	assert.Equal(t, interactive, first.notes[0].Text)
	assert.Equal(t, now.Add(retryDelay), first.next)
	now = now.Add(retryDelay)
	fail.Store(false)
	second := cache.refresh(ctx, key, first)
	require.Len(t, second.notes, 1)
	assert.Contains(t, second.notes[0].Text, "healthy A")
	assert.Contains(t, second.notes[0].Text, "recovered B")
	assert.NotContains(t, second.notes[0].Text, unavailable)
	assert.Contains(t, first.notes[0].Text, unavailable, "published snapshot is immutable")
	assert.EqualValues(t, 2, list.Load())
	assert.EqualValues(t, 2, parent.Load())
	assert.EqualValues(t, 2, a.Load())
	assert.EqualValues(t, 3, b.Load())
	now = now.Add(cacheTTL)
	fail.Store(true)
	third := cache.refresh(ctx, key, second)
	require.Len(t, third.notes, 1)
	assert.Contains(t, third.notes[0].Text, "recovered B（旧预览，更新失败）")
}

func testOverviewPreviewLimits(t *testing.T) {
	const uri = Root + "/2612/261217"
	large := strings.Repeat("x", maxPreviewResponseBytes+1)
	var blankPages, largePages atomic.Int32
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		out := map[string]any{"status": "ok"}
		switch r.URL.Path {
		case "/api/v1/fs/ls":
			out["result"] = []map[string]any{{"name": "blank.md", "isDir": false}, {"name": "large.md", "isDir": false}}
		case "/api/v1/content/abstract":
			out["result"] = "summary"
		case "/api/v1/content/read":
			if q.Get("uri") == uri+"/blank.md" {
				blankPages.Add(1)
				assert.Equal(t, "16", q.Get("limit"))
				switch q.Get("offset") {
				case "0", "16":
					out["result"] = strings.Repeat(" \r\n", 16)
				case "32":
					out["result"] = ""
				default:
					t.Errorf("unexpected blank page offset %s", q.Get("offset"))
					out["result"] = ""
				}
			} else {
				assert.Equal(t, uri+"/large.md", q.Get("uri"))
				if q.Get("limit") != "-1" {
					largePages.Add(1)
					assert.Equal(t, "16", q.Get("limit"))
				}
				out["result"] = large
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	got, err := s.readOverview(t.Context(), uri)
	require.NoError(t, err)
	assert.Contains(t, got, "- [blank.md]("+uri+"/blank.md)\n")
	assert.Contains(t, got, "- [large.md]("+uri+"/large.md)：预览过大")
	assert.EqualValues(t, 3, blankPages.Load())
	assert.EqualValues(t, 1, largePages.Load())
	full, err := s.client.Read(t.Context(), uri+"/large.md", 0, -1)
	require.NoError(t, err)
	assert.Equal(t, large, full)
}
