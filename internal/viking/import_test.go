package viking

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRootOnlyReceiptWaitsForAllFragments(t *testing.T) {
	const uri = Root + "/2612/261216/example.md"
	var listings atomic.Int32
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		var result any
		target := r.URL.Query().Get("uri")
		switch r.URL.Path {
		case "/api/v1/fs/stat":
			assert.Equal(t, uri, target)
			result = map[string]bool{"isDir": true}
		case "/api/v1/fs/ls":
			assert.Equal(t, uri, target)
			rows := []map[string]any{{"name": "example_1.md", "isDir": false}}
			if listings.Add(1) > 1 {
				rows = append(rows, map[string]any{"name": "example_2.md", "isDir": false})
			}
			result = rows
		case "/api/v1/content/read":
			switch target {
			case uri + "/example_1.md":
				result = "first"
			case uri + "/example_2.md":
				result = "last"
			default:
				t.Errorf("unexpected read %s", target)
				http.NotFound(w, r)
				return
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": result})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.awaitImport(ctx, uri, "first\n\nlast", map[string]any{"root_uri": uri}))
	require.EqualValues(t, 2, listings.Load(), "the first readable fragment must not advance extraction")
}

func TestAsyncMemoryImport(t *testing.T) {
	const source = "first\n\nlast"
	for _, tc := range []struct{ name, status, stage, wantErr string }{
		{"readable before summaries", "running", "processing_queue", ""},
		{"full text during source phase", "running", "source", ""},
		{"completed but body not yet visible", "completed", "", ""},
		{"failed after partial visibility", "failed", "", "parser broke"},
		{"cancelled after partial visibility", "cancelled", "", "cancelled"},
		{"unexpected final destination", "completed", "", "unexpected import destination"},
		{"local cancellation", "running", "source", "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var posts, polls, reads atomic.Int32
			var dest atomic.Value
			s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
				result := func(value any) { _ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": value}) }
				missing := func() {
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"status":"error","error":{"code":"NOT_FOUND","message":"not yet visible"}}`)
				}
				uri := r.URL.Query().Get("uri")
				target, _ := dest.Load().(string)
				n := polls.Load()
				switch r.URL.Path {
				case "/api/v1/resources/temp_upload":
					file, _, err := r.FormFile("file")
					if !assert.NoError(t, err) {
						return
					}
					defer file.Close()
					b, err := io.ReadAll(file)
					assert.NoError(t, err)
					assert.Equal(t, source, string(b))
					result(map[string]string{"temp_file_id": "upload"})
				case "/api/v1/resources":
					var args struct {
						To           string `json:"to"`
						Wait         bool   `json:"wait"`
						CreateParent bool   `json:"create_parent"`
						Upload       string `json:"temp_file_id"`
					}
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&args)) {
						return
					}
					assert.False(t, args.Wait)
					assert.True(t, args.CreateParent)
					assert.Equal(t, "upload", args.Upload)
					dest.Store(args.To)
					posts.Add(1)
					result(map[string]string{"task_id": "job"})
				case "/api/v1/tasks/job":
					n = polls.Add(1)
					task := map[string]any{"status": "running", "resource_id": target}
					if n >= 2 {
						task["status"] = tc.status
						task["stage"] = tc.stage
						task["error"] = "parser broke"
						if tc.name == "unexpected final destination" {
							task["result"] = map[string]string{"root_uri": target + "-wrong"}
						}
					}
					result(task)
				case "/api/v1/fs/stat":
					if target == "" {
						missing()
						return
					}
					assert.Equal(t, target, uri)
					if tc.status == "completed" && tc.wantErr == "" && n <= 2 {
						missing()
						return
					}
					result(map[string]bool{"isDir": true})
				case "/api/v1/fs/ls":
					assert.Equal(t, target, uri)
					if tc.name == "local cancellation" {
						cancel()
						return
					}
					entries := []map[string]any{{"name": "a_1.md", "isDir": false}}
					if n >= 2 {
						entries = append(entries, map[string]any{"name": "a_2.md", "isDir": false})
					}
					result(entries)
				case "/api/v1/content/read":
					reads.Add(1)
					switch uri {
					case target + "/a_1.md":
						result("first")
					case target + "/a_2.md":
						if tc.stage == "processing_queue" {
							result("last (parser rendering)")
						} else {
							result("last")
						}
					default:
						t.Errorf("unexpected read %q", uri)
					}
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			uri, err := s.Add(ctx, time.Date(2026, 12, 16, 9, 14, 21, 0, time.UTC), source)
			require.EqualValues(t, 1, posts.Load())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, uri)
				return
			}
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(uri, Root+"/2612/261216/261216-091421-"))
			require.Equal(t, dest.Load(), uri)
			require.GreaterOrEqual(t, reads.Load(), int32(2))
			wantPolls := int32(2)
			if tc.status == "completed" {
				wantPolls = 3
			}
			require.Equal(t, wantPolls, polls.Load())
		})
	}
}
