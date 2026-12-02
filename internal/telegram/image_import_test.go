package telegram

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestImportImageThenViewWithGetImage(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			history := openContextTestStore(t)
			images := vision.NewStore(t.TempDir(), history)
			path := filepath.Join(t.TempDir(), "image with spaces.png")
			if err := os.WriteFile(path, []byte(pngData), 0600); err != nil {
				t.Fatal(err)
			}
			ctx = conversation.WithImageStore(ctx, images)
			var activity []string
			ctx = tools.WithActivitySink(ctx, func(name, _ string) { activity = append(activity, name) })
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
			rec, err := images.Metadata(ctx, id)
			if err != nil || rec.UseCount != 0 {
				t.Fatalf("import read or missed the image catalog entry: %v", err)
			}
			lookup, _ := json.Marshal(idOnly)
			second.reply <- tickerTestResponse{calls: []tickerTestCall{{id: "lookup", name: "get_image", args: string(lookup)}}}
			third := waitTicker(t, ctx, requests)
			if len(third.imageURLs) != 1 || !strings.HasPrefix(third.imageURLs[0], "data:image/png;base64,") {
				t.Fatal("get_image did not materialize the imported image")
			}
			third.reply <- tickerTestResponse{text: "Viewed"}
			if err := waitTicker(t, ctx, done); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(activity, []string{"get_image"}) {
				t.Fatalf("wrong tool progress: %v", activity)
			}
			_, turns := loadContextTestTurns(t, history, tickerTestKey)
			if len(turns) != 1 || len(turns[0].ImageIDs) != 0 || len(turns[0].ToolRounds) != 2 {
				t.Fatal("wrong durable tool history")
			}
			imported := turns[0].ToolRounds[0].Calls[0]
			if imported.Name != "import_image" || imported.Arguments != string(args) || imported.Result == nil || *imported.Result != second.items[2].text {
				t.Fatal("import history lost original params or ID-only result")
			}
		})
	}
}

func TestImportImageFailuresAreToolResults(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	history := openContextTestStore(t)
	store := vision.NewStore(root, history)
	ctx = conversation.WithImageStore(ctx, store)
	ctx = tools.WithImageImportWorkspace(ctx, root)
	if err := os.WriteFile(filepath.Join(root, "malformed.png"), []byte("not PNG"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, code string }{
		{"missing.png", "image_not_found"},
		{root, "not_regular_file"},
		{"malformed.png", "invalid_image"},
		{"https://fixture.invalid/example.png", "invalid_path"},
	} {
		ctx := tools.WithActivitySink(ctx, func(string, string) { t.Error("import emitted progress") })
		args, _ := json.Marshal(map[string]string{"path": tc.path})
		result := tools.ForTurn(ctx, nil).Execute(ctx, "import_image", string(args))
		if result.Err != nil || result.Image != nil || result.Terminal != nil || result.Output != `{"error":"`+tc.code+`"}` {
			t.Fatalf("import failure was not a safe tool result: %+v", result)
		}
	}
	if tools.ForTurn(context.Background(), nil) != nil {
		t.Fatal("image tools were exposed without an image store")
	}
}
