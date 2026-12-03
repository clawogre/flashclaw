package telegram

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestPhotoAlbumQueueReservationAndSealing(t *testing.T) {
	q, other := newTopicInbox(), newTopicInbox()
	now := time.Now()
	member := func(group string, id int, caption string) incoming {
		return incoming{albumGroup: group, messageID: id, photoAllowed: true, attachment: &attachment{kind: "photo", caption: caption}}
	}
	first := member("A", 12, "third")
	if q.admit(first, now) != inboxAccepted || other.admit(member("A", 90, ""), now) != inboxAccepted {
		t.Fatal("could not reserve independent albums")
	}
	for i := 1; i < topicQueue; i++ {
		if q.admit(incoming{messageID: 100 + i, text: "later"}, now) != inboxAccepted {
			t.Fatal("could not fill the queue")
		}
	}
	if q.admit(member("A", 10, ""), now.Add(200*time.Millisecond)) != inboxAccepted ||
		q.admit(member("A", 11, "second"), now.Add(300*time.Millisecond)) != inboxAccepted ||
		q.admit(first, now.Add(600*time.Millisecond)) != inboxDuplicate ||
		q.admit(member("B", 30, ""), now) != inboxFull {
		t.Fatal("full queue lost or duplicated a reserved album")
	}
	if q.popAt(now.Add(950*time.Millisecond)) != (incoming{}) {
		t.Fatal("album or later messages escaped the quiet window")
	}
	sealed := q.popAt(now.Add(time.Second))
	if sealed.album == nil || sealed.messageID != 12 || len(sealed.album.members) != 3 ||
		sealed.album.members[0].messageID != 10 || sealed.album.caption() != "Photo 2:\nsecond\n\nPhoto 3:\nthird" {
		t.Fatal("album did not retain ordered and associated captions")
	}
	if x := other.popAt(now.Add(time.Second)); x.album == nil || len(x.album.members) != 1 || x.messageID != 90 {
		t.Fatal("album IDs crossed topic queues")
	}
	if q.admit(first, now.Add(2*time.Second)) != inboxDuplicate ||
		q.admit(member("A", 13, ""), now.Add(2*time.Second)) != inboxLateAlbum ||
		q.popAt(now.Add(2*time.Second)).messageID != 101 ||
		q.admit(member("C", 31, ""), now.Add(2*time.Second)) != inboxAccepted {
		t.Fatal("late album reopened or next distinct album failed")
	}

	delayed := newTopicInbox()
	if delayed.admit(member("queued", 1, ""), now) != inboxAccepted ||
		delayed.admit(member("queued", 2, ""), now.Add(time.Second)) != inboxAccepted ||
		delayed.popAt(now.Add(1100*time.Millisecond)) != (incoming{}) {
		t.Fatal("a queued member within the hard limit did not renew the quiet window")
	}
	if delayed.admit(member("queued", 3, ""), now.Add(albumHardWindow)) != inboxLateAlbum {
		t.Fatal("admitted a member beyond the hard window")
	}
	if failed := delayed.popAt(now.Add(albumHardWindow)); failed.album == nil || !failed.album.failed {
		t.Fatal("known late member left a partially deliverable album")
	}

	hard := newTopicInbox()
	for i := range 6 {
		if hard.admit(member("hard", i+1, ""), now.Add(time.Duration(i)*550*time.Millisecond)) != inboxAccepted {
			t.Fatal("hard-window member rejected early")
		}
	}
	if hard.popAt(now.Add(albumHardWindow)).album == nil {
		t.Fatal("quiet updates extended the hard window")
	}
}

func TestPhotoAlbumUsesOneOrderedUserMessageAndReply(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			history := openContextTestStore(t)
			media := newMediaTransport(t.TempDir(), nil)
			media.images = vision.NewStore(media.workspace, history)
			media.groups = history
			key := tickerTestKey
			const user = 710
			const answer = "One album answer"
			var bodies []string
			var urls, ids []string
			for i := range 6 {
				var b bytes.Buffer
				if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 8+i, 8))); err != nil {
					t.Fatal(err)
				}
				bodies = append(bodies, b.String())
				urls = append(urls, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(b.Bytes()))
				ids = append(ids, fmt.Sprintf("%x.png", sha1.Sum(b.Bytes())))
			}
			if id, err := media.images.Put(ctx, strings.NewReader(bodies[5])); err != nil || id != ids[5] {
				t.Fatalf("could not store literal-reference fixture: %v", err)
			}
			var captions [5]string
			var labeled [5]string
			for i := range captions {
				captions[i] = strings.Repeat("x", 900)
			}
			captions[0] += " Literal image://" + ids[5]
			captions[4] += " Distinct final caption tail"
			for i, caption := range captions {
				labeled[i] = fmt.Sprintf("Photo %d:\n%s", i+1, caption)
			}
			wantCaption := strings.Join(labeled[:], "\n\n")
			q := newTopicInbox()
			now := time.Now().Add(-time.Second)
			for i, index := range []int{2, 0, 4, 1, 3} {
				// Simulate separate deliveries with an interleaved, out-of-order batch.
				m := update(int64(i+1), 20+index, key.ThreadID, key.ChatID, user, "").Message
				m.MediaGroupID = "five-photo-fixture"
				m.Photo = []models.PhotoSize{{FileID: fmt.Sprint(index), Width: 8 + index, Height: 8}}
				m.Caption = captions[index]
				_, item, ok := route(m, key.ChatID, user, 100, "", nil)
				if !ok || q.admit(item, now.Add(time.Duration(i)*50*time.Millisecond)) != inboxAccepted {
					t.Fatal("photo update was not grouped")
				}
			}

			if q.popAt(now.Add(300*time.Millisecond)) != (incoming{}) {
				t.Fatal("album became available before the quiet window elapsed")
			}
			downloads := 0
			media.http = &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
				if downloads >= len(bodies) || !strings.HasSuffix(r.URL.Path, fmt.Sprintf("/photos/%d.png", downloads)) {
					t.Error("album downloaded an unexpected member")
					return nil, errors.New("unexpected download")
				}
				w := httptest.NewRecorder()
				if _, err := w.WriteString(bodies[downloads]); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
				downloads++
				return w.Result(), nil
			})}
			replies, missing := 0, 0
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "getFile":
					var index int
					if _, err := fmt.Sscan(r.FormValue("file_id"), &index); err != nil || index < 0 || index >= len(bodies) {
						t.Errorf("unexpected album file lookup: %v", err)
						w.WriteHeader(400)
					} else {
						telegramOK(w, models.File{FilePath: fmt.Sprintf("photos/%d.png", index), FileSize: int64(len(bodies[index]))})
					}
				case "sendRichMessage":
					replies++
					if replies == 1 && testRichMarkdown(t, r.FormValue("rich_message")) != answer {
						t.Error("wrong album reply")
					}
					telegramOK(w, models.Message{ID: 50})
				case "sendMessage":
					if strings.Contains(r.FormValue("text"), "media_group_unavailable") {
						missing++
					}
					telegramOK(w, models.Message{ID: 51})
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
				default:
					t.Errorf("unexpected mock Telegram method %s", method)
					w.WriteHeader(400)
				}
				return w.Result(), nil
			})
			album := q.pop()
			if album.album == nil || len(album.album.members) != 5 || q.pop() != (incoming{}) {
				t.Fatal("expected exactly one sealed turn before inference")
			}
			done := make(chan struct{})
			sess := conversation.New(provider, history, key)
			go func() {
				defer close(done)
				serveTurn(ctx, b, key, sess, q, album, zap.NewNop(), media, nil)
			}()
			req := waitTicker(t, ctx, requests)
			want := []tickerTestItem{{kind: "user", text: wantCaption}}
			for range 5 {
				want = append(want, tickerTestItem{kind: "image"})
			}
			label := "Telegram photo image references (in image part order):"
			for i, id := range ids[:5] {
				label += fmt.Sprintf("\n%d. image://%s", i+1, id)
			}
			if !slices.Equal(req.items, want) || !slices.Equal(req.imageURLs, urls[:5]) || !slices.Equal(req.imageLabels, []string{label}) || req.tools["manage_ticker"] {
				t.Error("album was not encoded as an ordered image list on a single user message")
			}
			req.reply <- tickerTestResponse{text: answer}
			waitTicker(t, ctx, done)
			_, rows := loadContextTestTurns(t, history, key)
			if replies != 1 || downloads != 5 || len(rows) != 1 || rows[0].Turn != (conversation.Turn{User: wantCaption, Assistant: answer}) ||
				!slices.Equal(rows[0].ImageIDs, ids[:5]) {
				t.Fatal("album did not persist as one turn and one reply")
			}
			result := make(chan error, 1)
			ctx = conversation.WithImageStore(ctx, media.images)
			go func() { _, err := sess.Reply(ctx, "Next text"); result <- err }()
			req = waitTicker(t, ctx, requests)
			want = append(want, tickerTestItem{kind: "assistant", text: answer}, tickerTestItem{kind: "user", text: "Next text"})
			if !slices.Equal(req.items, want) || !slices.Equal(req.imageURLs, urls[:5]) || !slices.Equal(req.imageLabels, []string{label}) {
				t.Error("album history failed to replay as one user message")
			}
			req.reply <- tickerTestResponse{text: "Next answer"}
			if err := waitTicker(t, ctx, result); err != nil {
				t.Fatal(err)
			}
			group, err := media.restoreGroup(ctx, key, mediaGroupReply{messageID: 22, kind: "photo", userID: user})
			if err != nil || group.ID != "five-photo-fixture" || !slices.Equal(groupReferences(group), ids[:5]) {
				t.Fatalf("member lookup did not restore exact group order: %v", err)
			}
			if _, err := media.restoreGroup(ctx, key, mediaGroupReply{groupID: group.ID, messageID: 200, kind: "photo", userID: user}); !errors.Is(err, errMediaGroupUnavailable) {
				t.Fatalf("unmatched late member bound to a completed group: %v", err)
			}
			target := update(9, 22, key.ThreadID, key.ChatID, user, "").Message
			target.Photo = []models.PhotoSize{{FileID: "never-download", Width: 1, Height: 1}}
			current := update(10, 60, key.ThreadID, key.ChatID, user, "Album question").Message
			current.ReplyToMessage = target // Resolve via the member binding, without a group ID.
			_, item, ok := route(current, key.ChatID, user, 100, "", nil)
			if !ok || item.groupReply == nil {
				t.Fatal("album quote was not routed")
			}
			quote := func(wantItems int, alreadyPresent bool) {
				t.Helper()
				go func() {
					serveTurn(ctx, b, key, sess, q, item, zap.NewNop(), media, nil)
					result <- nil
				}()
				req := waitTicker(t, ctx, requests)
				if len(req.items) != wantItems || !slices.Equal(req.imageURLs, urls[:5]) || !slices.Equal(req.imageLabels, []string{label}) {
					t.Error("album quote did not send exactly one labeled group")
				}
				if alreadyPresent && !strings.Contains(req.items[len(req.items)-1].text, label) {
					t.Error("current question did not reference the existing album")
				}
				req.reply <- tickerTestResponse{text: "Quoted answer"}
				if err := waitTicker(t, ctx, result); err != nil {
					t.Fatal(err)
				}
			}
			quote(10, true)
			if !serveContextCommand(ctx, b, key, sess, commandNew, zap.NewNop()) {
				t.Fatal("/new did not reset the conversation")
			}
			// The indexed album still exists, but a new attachment must take precedence.
			target.MediaGroupID = group.ID
			newPhoto := update(11, 61, key.ThreadID, key.ChatID, user, "").Message
			newPhoto.ReplyToMessage = target
			newPhoto.Photo = []models.PhotoSize{{FileID: "5", Width: 13, Height: 8}}
			_, newItem, ok := route(newPhoto, key.ChatID, user, 100, "", nil)
			if !ok || newItem.attachment == nil || newItem.groupReply != nil || newItem.photoReply != nil {
				t.Fatal("new photo reply was routed as a restoration")
			}
			go func() {
				serveTurn(ctx, b, key, sess, q, newItem, zap.NewNop(), media, nil)
				result <- nil
			}()
			req = waitTicker(t, ctx, requests)
			if !slices.Equal(req.items, []tickerTestItem{{kind: "user"}, {kind: "image"}}) ||
				!slices.Equal(req.imageURLs, urls[5:]) {
				t.Error("new photo reply included pixels from the old album")
			}
			req.reply <- tickerTestResponse{text: "New photo answer"}
			if err := waitTicker(t, ctx, result); err != nil {
				t.Fatal(err)
			}
			if downloads != 6 {
				t.Fatal("new photo reply did not download exactly one member")
			}
			if !serveContextCommand(ctx, b, key, sess, commandNew, zap.NewNop()) {
				t.Fatal("/new did not reset the new-photo turn")
			}
			quote(6, false)
			if err := os.Remove(filepath.Join(media.workspace, "image", ids[0][:2], ids[0])); err != nil {
				t.Fatal(err)
			}
			go func() {
				serveTurn(ctx, b, key, sess, q, item, zap.NewNop(), media, nil)
				result <- nil
			}()
			select {
			case req := <-requests:
				req.reply <- tickerTestResponse{fail: true}
				t.Fatal("missing album reached the model")
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
				if missing != 1 || downloads != 6 {
					t.Fatal("missing album did not fail locally without a download")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

		})
	}
}

func TestPhotoAlbumRejectsKnownUnavailableMember(t *testing.T) {
	album := photoAlbum{members: []incoming{
		{photoAllowed: true, attachment: &attachment{kind: "photo"}},
		{photoAllowed: false},
	}}
	if group, err := album.stage(t.Context(), nil, newMediaTransport(t.TempDir(), nil), conversation.Key{}); group.ID != "" || !errors.Is(err, errMediaGroupDownload) {
		t.Fatalf("incomplete album was admitted: %v", err)
	}
}

func TestCaptionlessAlbumToolRoundAndFollowUpReplay(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			history := openContextTestStore(t)
			images := vision.NewStore(t.TempDir(), history)
			id, err := images.Put(ctx, strings.NewReader(pngData))
			if err != nil {
				t.Fatal(err)
			}
			key := tickerTestKey
			ids := []string{id, id}
			turn, err := history.BeginImageTurn(ctx, key, "", "", ids)
			if err != nil {
				t.Fatal(err)
			}
			calls := []conversation.ToolCall{{ID: "fixture", Name: "read_file", Arguments: "{}"}}
			round, err := history.SaveToolRound(ctx, key, turn, "", calls)
			if err != nil {
				t.Fatal(err)
			}
			if err := history.SaveToolResult(ctx, key, turn, round, 0, "result text"); err != nil {
				t.Fatal(err)
			}
			literal := "image://" + id + " stays text"
			if err := history.AddTurnInputs(ctx, key, turn, literal); err != nil {
				t.Fatal(err)
			}
			if err := history.FinishTurn(ctx, key, turn, "Album answer"); err != nil {
				t.Fatal(err)
			}
			_, rows := loadContextTestTurns(t, history, key)
			if len(rows) != 1 || rows[0].User != literal || len(rows[0].ToolRounds) != 1 ||
				rows[0].ToolRounds[0].InputBytes != 0 || !slices.Equal(rows[0].ImageIDs, ids) {
				t.Fatal("captionless turn lost its stored image order or zero tool boundary")
			}
			done := make(chan error, 1)
			ctx = conversation.WithImageStore(ctx, images)
			go func() {
				_, err := conversation.New(provider, history, key).Reply(ctx, "Next")
				done <- err
			}()
			req := waitTicker(t, ctx, requests)
			want := []tickerTestItem{
				{kind: "user"}, {kind: "image"}, {kind: "image"},
				{kind: "call", id: "fixture", text: "read_file"},
				{kind: "result", id: "fixture", text: "result text"},
				{kind: "user", text: literal},
				{kind: "assistant", text: "Album answer"},
				{kind: "user", text: "Next"},
			}
			if !slices.Equal(req.items, want) || len(req.imageURLs) != 2 || req.imageURLs[0] != req.imageURLs[1] {
				t.Error("wrong captionless album wire replay")
			}
			req.reply <- tickerTestResponse{text: "Next answer"}
			if err := waitTicker(t, ctx, done); err != nil {
				t.Fatal(err)
			}
			rec, err := images.Metadata(ctx, id)
			if err != nil || rec.UseCount != 1 {
				t.Fatalf("identical parts did not share one image load: %d, %v", rec.UseCount, err)
			}
		})
	}
}

func TestAlbumReplyRestoresImagesAfterBudgetRecovery(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t", backend, mixed), func(t *testing.T) {
				limit := 30_000
				if mixed {
					limit = 32_000
				}
				ctx, requests, provider := tickerTestProviderWithPrompt(t, backend, "fixture", limit)
				store := openContextTestStore(t)
				images := vision.NewStore(t.TempDir(), store)
				id, err := images.Put(ctx, strings.NewReader(pngData))
				if err != nil {
					t.Fatal(err)
				}
				var otherPNG bytes.Buffer
				if err := png.Encode(&otherPNG, image.NewGray(image.Rect(0, 0, 7, 13))); err != nil {
					t.Fatal(err)
				}
				otherID, err := images.Put(ctx, &otherPNG)
				if err != nil {
					t.Fatal(err)
				}
				session := conversation.New(provider, store, tickerTestKey)
				done := make(chan error, 1)
				next := func() tickerTestRequest {
					t.Helper()
					select {
					case req := <-requests:
						return req
					case err := <-done:
						t.Fatalf("request ended early: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					return tickerTestRequest{}
				}
				post := func(text, group string, count int) {
					t.Helper()
					ids := make([]string, count)
					for i := range ids {
						ids[i] = id
						if group == "other" {
							ids[i] = otherID
						}
					}
					go func() {
						if mixed && group == "target" {
							metadata, selected := videoGroupText(conversation.MediaGroup{Kind: "photo", Members: []conversation.MediaGroupMember{
								{Kind: "photo", Reference: id},
								{Kind: "video", Reference: "media/inbound/fixture/video.mp4"},
								{Kind: "photo", Reference: id},
							}}, text)
							_, err := session.ReplyWithTelegramMediaGroup(ctx, metadata, selected, group, images)
							done <- err
							return
						}
						_, err := session.ReplyWithTelegramImageGroup(ctx, text, ids, group, images)
						done <- err
					}()
				}
				post("Other album", "other", 1)
				next().reply <- tickerTestResponse{text: "Other answer"}
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
				post("Target album", "target", 2)
				next().reply <- tickerTestResponse{text: "Target answer"}
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
				post("Which target?", "target", 2)
				req := next()
				ref := req.items[len(req.items)-1].text
				if len(req.imageURLs) != 3 || !strings.Contains(ref, "1. image://"+id+"\n2. image://"+id) || strings.Contains(ref, otherID) {
					t.Fatal("wrong album identity when reusing active pixels")
				}
				if mixed && (!strings.Contains(ref, "media/inbound/fixture/video.mp4") || !strings.Contains(ref, "Native-image positions refer to the earlier message")) {
					t.Fatal("active mixed-album reference lost the video path")
				}
				req.reply <- tickerTestResponse{text: "Fixture answer"}
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
				appendContextTestTurns(t, store, tickerTestKey, conversation.Turn{User: strings.Repeat("x", 25_000), Assistant: "Prior answer"})
				post(strings.Repeat("q", 4096), "target", 2)
				summary := next()
				if len(summary.items) == 0 || !strings.Contains(summary.items[0].text, "Target album") ||
					strings.Contains(summary.items[0].text, strings.Repeat("q", 100)) {
					t.Fatal("overflow did not compact only prior history")
				}
				summary.reply <- tickerTestResponse{text: "Album image reference: image://" + id}
				retry := next()
				if len(retry.imageURLs) != 2 || len(retry.imageLabels) != 1 || !strings.Contains(retry.imageLabels[0], "2. image://"+id) {
					t.Fatal("recovery lost or duplicated the requested album")
				}
				if mixed {
					current := retry.items[len(retry.items)-3].text
					if !strings.Contains(current, "media/inbound/fixture/video.mp4") ||
						!strings.Contains(current, strings.Repeat("q", 4096)) {
						t.Fatal("recovery lost the mixed album paths or question")
					}
				}
				retry.reply <- tickerTestResponse{text: "Recovered"}
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
