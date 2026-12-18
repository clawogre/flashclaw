package telegram

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

func TestImportImageProgress(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, mode := range []string{"import only", "import then view"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx, requests, provider := tickerTestModel(t, backend)
				lane := openTestTopic(t, tickerTestKey)
				history, images := lane.History, countTestImages(lane.Images)
				workspace := t.TempDir()
				path := filepath.Join("assets", "image with spaces.png")
				fixture := filepath.Join(workspace, path)
				displayPath := path
				if mode == "import then view" {
					fixture = filepath.Join(workspace, strings.Repeat("图", 55), strings.Repeat("片", 55), path)
					path = fixture
					runes := []rune(path)
					displayPath = string(runes[:50]) + "…" + string(runes[len(runes)-50:])
				}
				require.NoError(t, os.MkdirAll(filepath.Dir(fixture), 0700))
				require.NoError(t, os.WriteFile(fixture, []byte(pngData), 0600))
				ctx = conversation.WithImageStore(ctx, images)
				ctx = tools.WithImageImportWorkspace(ctx, workspace)
				b, calls := newReasoningSummaryTestBot(t, nil)
				progress := startTurnProgress(ctx, b, tickerTestKey)
				defer progress.finish()
				ctx = tools.WithActivitySink(ctx, progress.reportActivity)
				done := make(chan error, 1)
				go func() {
					_, err := conversation.New(provider, history, tickerTestKey).Reply(ctx, "View the fixture")
					done <- err
				}()

				first := waitTicker(t, ctx, requests)
				if !first.tools["import_image"] || !first.tools["get_image"] {
					t.Fatal("missing image tools")
				}
				args, _ := json.Marshal(map[string]string{"path": path})
				first.reply <- tickerTestResponse{calls: []tickerTestCall{{id: "import", name: "import_image", args: string(args)}}}
				second := waitTicker(t, ctx, requests)
				if len(second.imageURLs) != 0 || len(second.items) != 3 || second.items[2].kind != "result" {
					t.Fatal("import produced visual input")
				}
				var idOnly map[string]string
				if err := json.Unmarshal([]byte(second.items[2].text), &idOnly); err != nil || len(idOnly) != 1 || !vision.IsID(idOnly["image_id"]) {
					t.Fatal("import did not return exactly one image ID")
				}
				id := idOnly["image_id"]
				require.NoError(t, images.CheckStored(ctx, id))
				require.Zero(t, images.readCount(id))
				importLine := "📥 导入 " + displayPath
				sent := nextReasoningSummaryCall(t, calls, "sendRichMessage")
				require.Equal(t, strconv.FormatInt(tickerTestKey.ChatID, 10), sent.Get("chat_id"))
				require.Equal(t, strconv.Itoa(tickerTestKey.ThreadID), sent.Get("message_thread_id"))
				require.Equal(t, importLine, progressTextWithoutTimestamps(t, testProgressText(t, sent)))

				wantRounds := 1
				if mode == "import then view" {
					wantRounds++
					lookup, _ := json.Marshal(idOnly)
					second.reply <- tickerTestResponse{calls: []tickerTestCall{{id: "lookup", name: "get_image", args: string(lookup)}}}
					third := waitTicker(t, ctx, requests)
					require.Len(t, third.imageURLs, 1)
					require.True(t, strings.HasPrefix(third.imageURLs[0], "data:image/png;base64,"))
					edit := nextReasoningSummaryCall(t, calls, "editMessageText")
					require.Equal(t, "815", edit.Get("message_id"))
					require.Equal(t, importLine+"\n🖼 查看 "+id, progressTextWithoutTimestamps(t, testProgressText(t, edit)))
					third.reply <- tickerTestResponse{text: "Viewed"}
				} else {
					second.reply <- tickerTestResponse{text: "Imported"}
				}
				require.NoError(t, waitTicker(t, ctx, done))
				progress.finish()
				select {
				case call := <-calls:
					t.Fatalf("unexpected duplicate progress request: %s %v", call.method, call.form)
				default:
				}
				_, turns := loadContextTestTurns(t, history, tickerTestKey)
				require.Len(t, turns, 1)
				require.Empty(t, turns[0].ImageIDs)
				require.Len(t, turns[0].ToolRounds, wantRounds)
				imported := turns[0].ToolRounds[0].Calls[0]
				if imported.Name != "import_image" || imported.Arguments != string(args) || imported.Result == nil || *imported.Result != second.items[2].text {
					t.Fatal("import history lost original params or ID-only result")
				}
			})
		}
	}
}

func TestImportImageFailuresAreToolResults(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := openTestTopic(t, tickerTestKey).Images
	ctx = conversation.WithImageStore(ctx, store)
	ctx = tools.WithImageImportWorkspace(ctx, root)
	b, calls := newReasoningSummaryTestBot(t, nil)
	progress := startTurnProgress(ctx, b, tickerTestKey)
	defer progress.finish()
	ctx = tools.WithActivitySink(ctx, progress.reportActivity)
	require.NoError(t, os.WriteFile(filepath.Join(root, "malformed.png"), []byte("not PNG"), 0600))
	for _, tc := range []struct{ path, code string }{
		{"missing.png", "image_not_found"},
		{root, "not_regular_file"},
		{"malformed.png", "invalid_image"},
		{"https://fixture.invalid/example.png", "invalid_path"},
	} {
		args, _ := json.Marshal(map[string]string{"path": tc.path})
		result := tools.ForTurn(ctx, nil).Execute(ctx, "import_image", string(args))
		if result.Err != nil || result.Image != nil || result.Terminal != nil || result.Output != `{"error":"`+tc.code+`"}` {
			t.Fatalf("import failure was not a safe tool result: %+v", result)
		}
	}
	progress.finish()
	select {
	case call := <-calls:
		t.Fatalf("failed import emitted progress: %s %v", call.method, call.form)
	default:
	}
	require.Nil(t, tools.ForTurn(context.Background(), nil), "image tools were exposed without an image store")
}
