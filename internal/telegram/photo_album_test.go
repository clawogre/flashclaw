package telegram

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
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
	require.NotNil(t, sealed.album)
	require.Equal(t, 12, sealed.messageID, "album envelope")
	require.Len(t, sealed.album.members, 3)
	require.Equal(t, 10, sealed.album.members[0].messageID, "first ordered album member")
	require.Equal(t, "Photo 2:\nsecond\n\nPhoto 3:\nthird", sealed.album.caption())
	otherAlbum := other.popAt(now.Add(time.Second))
	require.NotNil(t, otherAlbum.album)
	require.Len(t, otherAlbum.album.members, 1)
	require.Equal(t, 90, otherAlbum.messageID, "album IDs crossed topic queues")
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
	require.NotNil(t, hard.popAt(now.Add(albumHardWindow)).album, "quiet updates extended the hard window")
}

func TestPhotoAlbumUsesOneOrderedUserMessageAndReply(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			logDir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(ctx, logDir, zap.NewNop(), nil)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, daily.Close()) })
			ctx = servicelog.WithLogger(ctx, daily.Logger())
			key := conversation.Key{ChatID: -40, ThreadID: 42}
			const user = 710
			workspace := t.TempDir()
			_, channels := storetest.Open(t, workspace)
			lane := bindTestTopic(t, channels, user, key)
			history := lane.History
			ctx = withTopicTickers(ctx, history, key, func() time.Time { return tickerTestStart })
			seedTicker(t, history, key)
			media := newMediaTransport(workspace, nil)
			media.images = lane.Images
			media.dataDir = lane.DataDirectory()
			media.groups = scopedMediaGroups{session: lane, userID: user}
			const answer = "One album answer"
			var bodies []string
			var urls, ids []string
			for i := range 6 {
				var b bytes.Buffer
				require.NoError(t, png.Encode(&b, image.NewGray(image.Rect(0, 0, 8+i, 8))))
				bodies = append(bodies, b.String())
				urls = append(urls, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(b.Bytes()))
				ids = append(ids, fmt.Sprintf("%x.png", sha1.Sum(b.Bytes())))
			}
			id, err := media.images.Put(ctx, strings.NewReader(bodies[5]))
			require.NoError(t, err, "store literal-reference fixture")
			require.Equal(t, ids[5], id, "literal-reference fixture ID")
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
			wantIDs := make(map[int64]int)
			for i, index := range []int{2, 0, 4, 1, 3} {
				// Simulate separate deliveries with an interleaved, out-of-order batch.
				m := update(int64(i+1), 20+index, key.ThreadID, key.ChatID, user, "").Message
				m.MediaGroupID = "five-photo-fixture"
				m.Photo = []models.PhotoSize{{FileID: fmt.Sprint(index), Width: 8 + index, Height: 8}}
				m.Caption = captions[index]
				_, item, ok := route(m, key.ChatID, user, 100, "", nil)
				item.update = updateIdentity{updateID: int64(i + 1)}
				wantIDs[item.update.updateID] = m.ID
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
				case "sendRichMessage", "editMessageText":
					if isProgressRich(r.FormValue("rich_message")) {
						testProgressMarkdown(t, r.MultipartForm.Value)
					} else {
						replies++
						if replies == 1 && testRichMarkdown(t, r.FormValue("rich_message")) != answer {
							t.Error("wrong album reply")
						}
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
			require.NotNil(t, album.album, "sealed album")
			require.Len(t, album.album.members, 5, "sealed members")
			require.True(t, q.pop() == (incoming{}), "expected only one sealed turn before inference")
			done := make(chan struct{})
			sess := conversation.New(provider, history, key)
			go func() {
				defer close(done)
				logTelegramItem(ctx, key, album, "dispatch", "dequeued")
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
			assert.Equal(t, want, req.items, "single user message with ordered image parts")
			assert.Equal(t, urls[:5], req.imageURLs, "album image order")
			assert.Equal(t, []string{label}, req.imageLabels, "album image labels")
			checkTelegramToolCatalog(t, req)
			req.reply <- tickerTestResponse{calls: []tickerTestCall{{"album-remove", "manage_ticker", `{"action":"remove","name":"report"}`}}}
			continued := waitTicker(t, ctx, requests)
			require.Equal(t, req.toolWire, continued.toolWire)
			require.Len(t, continued.items, len(want)+2)
			require.Equal(t, want, continued.items[:len(want)])
			require.Equal(t, tickerTestItem{kind: "call", id: "album-remove", text: "manage_ticker"}, continued.items[len(want)])
			require.JSONEq(t, `{"tickers":[]}`, continued.items[len(want)+1].text)
			timers, err := history.ListTickers(ctx, key, tickerTestStart)
			require.NoError(t, err)
			require.Empty(t, timers)
			continued.reply <- tickerTestResponse{text: answer}
			waitTicker(t, ctx, done)
			_, rows := loadContextTestTurns(t, history, key)
			require.Equal(t, 1, replies, "album reply count")
			require.Equal(t, 5, downloads, "album download count")
			require.Len(t, rows, 1, "stored album turns")
			require.Equal(t, conversation.Turn{User: wantCaption, Assistant: answer}, rows[0].Turn)
			require.Equal(t, ids[:5], rows[0].ImageIDs, "stored image order")
			paths, err := filepath.Glob(filepath.Join(logDir, "*.log"))
			require.NoError(t, err)
			gotTurns, gotDequeues := make(map[int64]int), make(map[int64]int)
			var turnID string
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					if line == "" {
						continue
					}
					var row struct {
						Msg, Outcome string
						Update       int64  `json:"update_id"`
						Message      int    `json:"message_id"`
						Turn         string `json:"turn_id"`
					}
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row.Msg != "Telegram update" {
						continue
					}
					switch row.Outcome {
					case "dequeued":
						assert.NotContains(t, gotDequeues, row.Update)
						gotDequeues[row.Update] = row.Message
					case "turn_started":
						assert.NotContains(t, gotTurns, row.Update)
						gotTurns[row.Update] = row.Message
						assert.NotEmpty(t, row.Turn)
						if turnID == "" {
							turnID = row.Turn
						}
						assert.Equal(t, turnID, row.Turn)
					}
				}
			}
			assert.Equal(t, wantIDs, gotDequeues)
			assert.Equal(t, wantIDs, gotTurns)
			result := make(chan error, 1)
			ctx = conversation.WithImageStore(ctx, media.images)
			go func() { _, err := sess.Reply(ctx, "Next text"); result <- err }()
			req = waitTicker(t, ctx, requests)
			want = append(slices.Clone(continued.items), tickerTestItem{kind: "assistant", text: answer}, tickerTestItem{kind: "user", text: "Next text"})
			assert.Equal(t, want, req.items, "album history must replay as one user message")
			assert.Equal(t, urls[:5], req.imageURLs, "replayed image order")
			assert.Equal(t, []string{label}, req.imageLabels, "replayed image labels")
			req.reply <- tickerTestResponse{text: "Next answer"}
			require.NoError(t, waitTicker(t, ctx, result))
			group, err := media.restoreGroup(ctx, key, mediaGroupReply{messageID: 22, kind: "photo", userID: user})
			require.NoError(t, err, "restore album by member")
			require.Equal(t, "five-photo-fixture", group.ID)
			require.Equal(t, ids[:5], groupReferences(group), "restored member order")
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
			quote(12, true)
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
			require.NoError(t, waitTicker(t, ctx, result))
			require.Equal(t, 6, downloads, "new photo reply did not download exactly one member")
			if !serveContextCommand(ctx, b, key, sess, commandNew, zap.NewNop()) {
				t.Fatal("/new did not reset the new-photo turn")
			}
			quote(6, false)
			require.NoError(t, os.Remove(filepath.Join(workspace, "image", ids[0][:2], ids[0])))
			require.ErrorIs(t, lane.Images.CheckStored(ctx, ids[0]), os.ErrNotExist)
			go func() {
				serveTurn(ctx, b, key, sess, q, item, zap.NewNop(), media, nil)
				result <- nil
			}()
			select {
			case req := <-requests:
				req.reply <- tickerTestResponse{fail: true}
				t.Fatal("missing album reached the model")
			case err := <-result:
				require.NoError(t, err)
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
			lane := openTestTopic(t, tickerTestKey)
			history, images := lane.History, countTestImages(lane.Images)
			id, err := images.Put(ctx, strings.NewReader(pngData))
			require.NoError(t, err)
			key := tickerTestKey
			ids := []string{id, id}
			turn, err := history.BeginImageTurn(ctx, key, "", "", ids)
			require.NoError(t, err)
			calls := []conversation.ToolCall{{ID: "fixture", Name: "read_file", Arguments: "{}"}}
			round, err := history.SaveToolRound(ctx, key, turn, "", calls)
			require.NoError(t, err)
			require.NoError(t, history.SaveToolResult(ctx, key, turn, round, 0, "result text"))
			literal := "image://" + id + " stays text"
			require.NoError(t, history.AddTurnInputs(ctx, key, turn, literal))
			require.NoError(t, history.FinishTurn(ctx, key, turn, "Album answer"))
			_, rows := loadContextTestTurns(t, history, key)
			require.Len(t, rows, 1, "stored captionless turns")
			require.Equal(t, literal, rows[0].User, "stored follow-up text")
			require.Len(t, rows[0].ToolRounds, 1)
			require.Zero(t, rows[0].ToolRounds[0].InputBytes, "tool boundary before follow-up text")
			require.Equal(t, ids, rows[0].ImageIDs, "stored image order")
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
			assert.Equal(t, want, req.items, "captionless replay order")
			if assert.Len(t, req.imageURLs, 2, "captionless replay images") {
				assert.Equal(t, req.imageURLs[0], req.imageURLs[1], "repeated image bytes")
			}
			req.reply <- tickerTestResponse{text: "Next answer"}
			require.NoError(t, waitTicker(t, ctx, done))
			require.Equal(t, 1, images.readCount(id), "identical parts should share an image load")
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
				lane := openTestTopic(t, tickerTestKey)
				store, images := lane.History, lane.Images
				id, err := images.Put(ctx, strings.NewReader(pngData))
				require.NoError(t, err)
				var otherPNG bytes.Buffer
				require.NoError(t, png.Encode(&otherPNG, image.NewGray(image.Rect(0, 0, 7, 13))))
				otherID, err := images.Put(ctx, &otherPNG)
				require.NoError(t, err)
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
							}}, nil, text)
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
				require.NoError(t, waitTicker(t, ctx, done))
				post("Target album", "target", 2)
				next().reply <- tickerTestResponse{text: "Target answer"}
				require.NoError(t, waitTicker(t, ctx, done))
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
				require.NoError(t, waitTicker(t, ctx, done))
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
				require.NoError(t, waitTicker(t, ctx, done))
			})
		}
	}
}
