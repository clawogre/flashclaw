package viking

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOverviewComposition(t *testing.T) {
	const uri = Root + "/2612/261217"
	long := strings.Repeat("🧠", 99)
	childAbstract := strings.Repeat("字", 101) + "\n\n第二段"
	for _, count := range []int{0, 100, 102} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var lists, previews, fallback atomic.Int32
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
					assert.Equal(t, "0", q.Get("offset"))
					if q.Get("limit") == "-1" {
						assert.Equal(t, uri+"/002.md", target)
						fallback.Add(1)
						out["result"] = strings.Repeat("\n", 17) + "# 深处第一行\n第二行不显示"
					} else {
						previews.Add(1)
						assert.Equal(t, "16", q.Get("limit"))
						switch target {
						case uri + "/000.md":
							out["result"] = "\r\n \t\r\n" + long + "甲乙\r\n第二行不显示"
						case uri + "/002.md":
							out["result"] = strings.Repeat("\n", 15)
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
			assert.EqualValues(t, 1, fallback.Load())
		})
	}
}
