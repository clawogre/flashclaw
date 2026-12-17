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
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/servicelog"
)

func TestRootOnlyReceiptWaitsForFullFile(t *testing.T) {
	const uri = Root + "/2612/261216/example.md"
	var reads atomic.Int32
	s := mockStore(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, uri, r.URL.Query().Get("uri"))
		var result any
		switch r.URL.Path {
		case "/api/v1/fs/stat":
			result = map[string]bool{"isDir": false}
		case "/api/v1/content/read":
			result = "first"
			if reads.Add(1) > 1 {
				result = "first\n\nlast"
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
	require.NoError(t, s.awaitImport(ctx, uri, "first\n\nlast", map[string]any{"root_uri": uri}, time.Now()))
	require.EqualValues(t, 2, reads.Load())
}

func TestAsyncMemoryImport(t *testing.T) {
	const (
		source           = "first\n\nlast"
		parent           = Root + "/2612/261216"
		namePattern      = `^261216-0914[0-9a-z]{2}\.md$`
		occupiedNameCase = "skips occupied filename"
	)
	for _, tc := range []struct{ name, status, stage, wantErr string }{
		{"readable before summaries", "running", "processing_queue", ""},
		{occupiedNameCase, "running", "processing_queue", ""},
		{"full text during source phase", "running", "source", ""},
		{"completed but body not yet visible", "completed", "", ""},
		{"failed after partial visibility", "failed", "", "parser broke"},
		{"cancelled after partial visibility", "cancelled", "", "cancelled"},
		{"unexpected final destination", "completed", "", "unexpected import destination"},
		{"unexpected directory", "running", "source", "expected a flat memory file"},
		{"unnamed task later confirmed", "running", "processing_queue", ""},
		{"unnamed task later renamed", "completed", "", "unexpected import destination"},
		{"local cancellation", "running", "source", "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.DebugLevel)
			ctx, cancel := context.WithCancel(servicelog.WithLogger(t.Context(), zap.New(core).With(zap.Int64("epoch_id", 42))))
			defer cancel()
			var posts, polls, reads atomic.Int32
			var dest, occupied atomic.Value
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
						To           *string        `json:"to"`
						Parent       string         `json:"parent"`
						Name         string         `json:"source_name"`
						Args         map[string]any `json:"args"`
						Wait         bool           `json:"wait"`
						CreateParent bool           `json:"create_parent"`
						Upload       string         `json:"temp_file_id"`
					}
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&args)) {
						return
					}
					assert.False(t, args.Wait)
					assert.True(t, args.CreateParent)
					assert.Equal(t, "upload", args.Upload)
					assert.Nil(t, args.To)
					assert.Equal(t, parent, args.Parent)
					assert.Equal(t, map[string]any{"parse_mode": "no_split"}, args.Args)
					assert.Regexp(t, namePattern, args.Name)
					uri := args.Parent + "/" + args.Name
					if tc.name == occupiedNameCase {
						assert.NotNil(t, occupied.Load())
						assert.NotEqual(t, occupied.Load(), uri)
					}
					dest.Store(uri)
					posts.Add(1)
					result(map[string]string{"task_id": "job"})
				case "/api/v1/tasks/job":
					n = polls.Add(1)
					task := map[string]any{"status": "running", "resource_id": target}
					if tc.name == "unnamed task later renamed" || tc.name == "unnamed task later confirmed" {
						delete(task, "resource_id")
					}
					if n >= 2 {
						task["status"] = tc.status
						task["stage"] = tc.stage
						task["error"] = "parser broke"
						if tc.name == "unnamed task later confirmed" {
							task["result"] = map[string]string{"root_uri": target + "/"}
						}
						if tc.name == "unexpected final destination" || tc.name == "unnamed task later renamed" {
							task["result"] = map[string]string{"root_uri": target + "-wrong"}
						}
					}
					result(task)
				case "/api/v1/fs/stat":
					if target == "" {
						if tc.name == occupiedNameCase && occupied.CompareAndSwap(nil, uri) {
							assert.Regexp(t, namePattern, strings.TrimPrefix(uri, parent+"/"))
							result(map[string]bool{"isDir": false})
							return
						}
						missing()
						return
					}
					assert.Equal(t, target, uri)
					if tc.status == "completed" && tc.wantErr == "" && n <= 2 {
						missing()
						return
					}
					result(map[string]bool{"isDir": tc.name == "unexpected directory"})
				case "/api/v1/content/read":
					assert.Equal(t, target, uri)
					reads.Add(1)
					if tc.name == "local cancellation" {
						cancel()
						return
					}
					if n < 2 {
						result("first")
					} else if tc.stage == "processing_queue" {
						result(source + " (parser rendering)")
					} else {
						result(source)
					}
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			uri, err := s.Add(ctx, time.Date(2026, 12, 16, 9, 14, 21, 0, time.UTC), source)
			require.EqualValues(t, 1, posts.Load())
			rows := logs.FilterMessage(importEvent).All()
			require.NotEmpty(t, rows)
			var states, readsLogged []string
			for _, row := range rows {
				f := row.ContextMap()
				require.EqualValues(t, 42, f["epoch_id"])
				require.Equal(t, dest.Load(), f["uri"])
				require.EqualValues(t, len(source), f["source_bytes"])
				raw, e := json.Marshal(f)
				require.NoError(t, e)
				require.NotContains(t, string(raw), `"first"`)
				require.NotContains(t, string(raw), `"last"`)
				require.NotContains(t, string(raw), "parser rendering")
				require.NotContains(t, string(raw), "fixture")
				if f["event"] != "submit" {
					require.Equal(t, "job", f["task_id"])
				}
				switch f["event"] {
				case "task_state":
					states = append(states, f["task_status"].(string))
				case "readback":
					readsLogged = append(readsLogged, f["read_state"].(string))
				}
			}
			require.Equal(t, "submit", rows[0].ContextMap()["event"])
			require.Equal(t, "receipt", rows[1].ContextMap()["event"])
			finish := rows[len(rows)-1].ContextMap()
			require.Equal(t, "finish", finish["event"])
			require.Contains(t, finish, "elapsed_ms")
			require.EqualValues(t, polls.Load(), finish["polls"])
			if tc.wantErr != "" {
				require.Equal(t, "failed", finish["outcome"])
			} else {
				require.Equal(t, "success", finish["outcome"])
				require.EqualValues(t, 1, finish["fragments"])
				bytes := len(source)
				decision := "source_match"
				if tc.stage == "processing_queue" {
					bytes += len(" (parser rendering)")
					decision = "published_readable"
				}
				require.EqualValues(t, bytes, finish["read_bytes"])
				require.Equal(t, decision, finish["decision"])
			}
			if tc.status == "completed" && tc.wantErr == "" {
				require.Equal(t, []string{"running", "completed"}, states)
				require.Equal(t, []string{"not_found", "source_match"}, readsLogged)
			}
			if tc.status == "failed" {
				require.Equal(t, []string{"partial"}, readsLogged)
				require.Equal(t, "failed", finish["task_status"])
				require.EqualValues(t, 1, finish["fragments"])
			}
			if tc.name == "unnamed task later renamed" {
				require.Zero(t, reads.Load())
				require.Equal(t, []string{"awaiting_destination"}, readsLogged)
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, uri)
				return
			}
			require.NoError(t, err)
			require.Regexp(t, namePattern, strings.TrimPrefix(uri, parent+"/"))
			require.Equal(t, dest.Load(), uri)
			require.Positive(t, reads.Load())
			wantPolls := int32(2)
			if tc.status == "completed" {
				wantPolls = 3
			}
			require.Equal(t, wantPolls, polls.Load())
		})
	}
}
