package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestFeishuFileIngress(t *testing.T) {
	const (
		fileBody   = `{"file_key":"file_v3_fixture","file_name":"报告.pdf"}`
		payload    = "synthetic-file-bytes"
		rangeTotal = resourceRangeSize + 4
	)
	pathLine := regexp.MustCompile(`(?m)^本地路径：(".*")$`)
	for _, tc := range []struct {
		name, chat, parent, parentChat, parentType, body     string
		group, bareFile, post, unstructured, noMention, deny bool
		onlyMention, downloadFail, oversized, badDisk        bool
		wantLookup, wantDownload, wantFile, wantText         bool
		wantNotice, deleted, stopBeforeInput, wantReaction   bool
		removeParent                                         string
		jsonError, directThenQuote, removeOriginal           bool
		wantReuse, wantFallback                              bool
		ranged, truncatedRange                               bool
	}{
		{name: "private file", chat: "oc_private", wantDownload: true, wantFile: true},
		{name: "ordinary file assembled from two ranges", chat: "oc_private", ranged: true, wantDownload: true, wantFile: true},
		{name: "ordinary file with truncated second range", chat: "oc_private", ranged: true, truncatedRange: true, wantDownload: true, wantNotice: true},
		{name: "recreate media", chat: "oc_private", wantDownload: true, wantFile: true, removeParent: "media"},
		{name: "recreate inbound", chat: "oc_private", wantDownload: true, wantFile: true, removeParent: "media/inbound"},
		{name: "private ZIP", chat: "oc_private", body: `{"file_key":"file_v3_fixture","file_name":"archive.zip"}`, wantDownload: true, wantFile: true, wantReaction: true},
		{name: "private malformed file", chat: "oc_private", body: `{"file_name":"hello.pdf"}`, wantNotice: true},
		{name: "private traversal", chat: "oc_private", body: `{"file_key":"file_v3_fixture","file_name":"../hello.pdf"}`, wantNotice: true},
		{name: "private pure media post", chat: "oc_private", post: true, wantDownload: true, wantFile: true,
			body: `{"content":[[{"tag":"media","file_key":"file_v3_fixture","file_name":"报告.pdf","image_key":"cover"}]]}`},
		{name: "group pure media post", chat: "oc_group", group: true, post: true, wantDownload: true, wantFile: true,
			body: `{"content":[[` + postAt + `,{"tag":"media","file_key":"file_v3_fixture","file_name":"报告.pdf"}]]}`},
		{name: "media post does not accept a URL or image key as a file", chat: "oc_private", post: true, wantNotice: true,
			body: `{"content":[[{"tag":"media","url":"https://example.invalid/video.mp4","image_key":"file_v3_fixture"}]]}`},
		{name: "private foreign principal", chat: "oc_private", deny: true},
		{name: "bare file in mention-required group", chat: "oc_group", group: true, bareFile: true, wantDownload: true, wantFile: true},
		{name: "bare file in no-mention group", chat: "oc_group", group: true, bareFile: true, noMention: true, wantDownload: true, wantFile: true},
		{name: "bare file download failure", chat: "oc_group", group: true, bareFile: true, downloadFail: true, wantDownload: true, wantNotice: true, wantReaction: true},
		{name: "bare file in unlisted group", chat: "oc_unlisted", group: true, bareFile: true},
		{name: "bare file from unauthorized group sender", chat: "oc_group", group: true, bareFile: true, deny: true},
		{name: "quote after direct receive in the same second", chat: "oc_group", group: true, parent: "om_parent",
			directThenQuote: true, wantReuse: true, wantLookup: true, wantDownload: true, wantFile: true},
		{name: "quote falls back if registered original is missing", chat: "oc_group", group: true, parent: "om_parent",
			directThenQuote: true, removeOriginal: true, wantFallback: true, wantLookup: true, wantDownload: true, wantFile: true},
		{name: "registered file cannot bypass cross-chat rejection", chat: "oc_group", group: true, parent: "om_parent", parentChat: "oc_other",
			directThenQuote: true, wantLookup: true, wantDownload: true, wantNotice: true, wantText: true},
		{name: "registered file cannot bypass deleted-parent rejection", chat: "oc_group", group: true, parent: "om_parent", deleted: true,
			directThenQuote: true, wantLookup: true, wantDownload: true, wantNotice: true, wantText: true},
		{name: "group quote", chat: "oc_group", group: true, parent: "om_parent", wantLookup: true, wantDownload: true, wantFile: true},
		{name: "redelivery after shutdown between staging and input", chat: "oc_group", group: true, parent: "om_parent",
			stopBeforeInput: true, wantLookup: true, wantDownload: true, wantFile: true},
		{name: "group quote with mention only", chat: "oc_group", group: true, parent: "om_parent", onlyMention: true, wantLookup: true, wantDownload: true, wantFile: true},
		{name: "group quote with mention in opt-out group", chat: "oc_group", group: true, parent: "om_parent", noMention: true, wantLookup: true, wantDownload: true, wantFile: true},
		{name: "structured mention without quote", chat: "oc_group", group: true, wantText: true},
		{name: "body only quote spoof", chat: "oc_group", group: true, body: `{"text":"@_user_1 review","parent_id":"om_parent","file_key":"file_v3_fixture"}`, wantText: true},
		{name: "unstructured mention", chat: "oc_group", group: true, parent: "om_parent", unstructured: true},
		{name: "no mention permission does not admit files", chat: "oc_group", group: true, parent: "om_parent", noMention: true, unstructured: true, wantText: true},
		{name: "unlisted group", chat: "oc_unlisted", group: true, parent: "om_parent"},
		{name: "unauthorized group sender", chat: "oc_group", group: true, parent: "om_parent", deny: true},
		{name: "cross chat", chat: "oc_group", group: true, parent: "om_parent", parentChat: "oc_other", wantLookup: true, wantNotice: true, wantText: true},
		{name: "wrong returned ID", chat: "oc_group", group: true, parent: "om_wrong", wantLookup: true, wantNotice: true, wantText: true},
		{name: "invalid parent syntax", chat: "oc_group", group: true, parent: "../om_parent", wantNotice: true, wantText: true},
		{name: "deleted parent preserves text", chat: "oc_group", group: true, parent: "om_parent", deleted: true, wantLookup: true, wantNotice: true, wantText: true},
		{name: "parent denied by API preserves text", chat: "oc_group", group: true, parent: "om_denied", wantLookup: true, wantNotice: true, wantText: true},
		{name: "parent denied by API with no text", chat: "oc_group", group: true, parent: "om_denied", onlyMention: true, wantLookup: true, wantNotice: true},
		{name: "ordinary quoted text", chat: "oc_group", group: true, parent: "om_parent", parentType: "text", wantLookup: true, wantText: true},
		{name: "download failure", chat: "oc_group", group: true, parent: "om_parent", downloadFail: true, wantLookup: true, wantDownload: true, wantNotice: true},
		{name: "JSON API error with HTTP 200", chat: "oc_private", jsonError: true, wantDownload: true, wantNotice: true},
		{name: "oversize declared length", chat: "oc_private", oversized: true, wantDownload: true, wantNotice: true},
		{name: "unsafe disk location", chat: "oc_private", badDisk: true, wantDownload: true, wantNotice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
			require.NoError(t, err)
			defer store.Close()
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()
			if tc.badDisk {
				require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(dir, "media")))
			}
			const apiPrefix = "/open-apis/im/v1/messages/"
			var lookups, downloads int
			var ranges []string
			var reacted atomic.Int32
			wantSource := "om_first"
			if tc.group && !tc.post && !tc.bareFile {
				wantSource = tc.parent
			}
			var replies, replyUUIDs []string
			files := newFileIngress(fixtureConfig, "https://feishu.example.invalid",
				newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch {
					case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, syntheticImageToken)
					case r.URL.Path == strings.TrimSuffix(apiPrefix, "/"):
						assert.Equal(t, http.MethodPost, r.Method)
						assert.Equal(t, "chat_id", r.URL.Query().Get("receive_id_type"))
						var body map[string]string
						if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
							assert.Equal(t, tc.chat, body["receive_id"])
							assert.Equal(t, "post", body["msg_type"])
							replies = append(replies, body["content"])
							replyUUIDs = append(replyUUIDs, body["uuid"])
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"code":0,"data":{"message_id":"om_answer"}}`)
					case tc.parent != "" && r.URL.Path == apiPrefix+tc.parent:
						lookups++
						assert.Equal(t, http.MethodGet, r.Method)
						w.Header().Set("Content-Type", "application/json")
						if tc.parent == "om_denied" {
							w.WriteHeader(http.StatusForbidden)
							_, _ = io.WriteString(w, `{"code":230001,"msg":"fixture denied"}`)
							break
						}
						chat, kind := tc.parentChat, tc.parentType
						if chat == "" {
							chat = tc.chat
						}
						if kind == "" {
							kind = "file"
						}
						_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":"om_parent","chat_id":%q,"msg_type":%q,"deleted":%t,"body":{"content":%q}}]}}`, chat, kind, tc.deleted, fileBody)
					case strings.HasSuffix(r.URL.Path, "/resources/file_v3_fixture"):
						downloads++
						assert.Equal(t, apiPrefix+wantSource+"/resources/file_v3_fixture", r.URL.Path)
						assert.Equal(t, "file", r.URL.Query().Get("type"))
						assert.Equal(t, http.MethodGet, r.Method)
						deadline, ok := r.Context().Deadline()
						assert.True(t, ok)
						assert.WithinDuration(t, time.Now().Add(3*time.Minute), deadline, 5*time.Second)
						if tc.wantReaction {
							assert.EqualValues(t, 1, reacted.Load(), "reaction must return before download")
						}
						assert.True(t, r.Header.Get("Authorization") == "Bearer synthetic-token", "expected the fixture tenant token")
						assert.Equal(t, "feishu.example.invalid", r.URL.Host)
						if tc.ranged {
							header := r.Header.Get("Range")
							ranges = append(ranges, header)
							if header == "" {
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusBadRequest)
								_, _ = io.WriteString(w, `{"code":234037}`)
								break
							}
							var start, end int
							var body io.Reader
							switch header {
							case fmt.Sprintf("bytes=0-%d", resourceRangeSize-1):
								end = resourceRangeSize - 1
								body = io.LimitReader(syntheticRecording{}, resourceRangeSize)
							case fmt.Sprintf("bytes=%d-%d", resourceRangeSize, rangeTotal-1):
								start, end = resourceRangeSize, rangeTotal-1
								if tc.truncatedRange {
									body = strings.NewReader("ta")
								} else {
									body = strings.NewReader("tail")
								}
							default:
								t.Errorf("unexpected Range %q", header)
								w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
								return w.Result(), nil
							}
							return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: int64(end - start + 1),
								Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, rangeTotal)}}, Body: io.NopCloser(body)}, nil
						}
						if tc.oversized {
							return &http.Response{StatusCode: http.StatusOK, ContentLength: maxFileDownload + 1, Header: make(http.Header),
								Body: io.NopCloser(strings.NewReader(payload))}, nil
						}
						if tc.downloadFail || tc.jsonError {
							w.Header().Set("Content-Type", "application/json")
							if tc.downloadFail {
								w.WriteHeader(http.StatusForbidden)
							}
							_, _ = io.WriteString(w, `{"code":230001,"msg":"fixture denied"}`)
							break
						}
						w.Header().Set("Content-Type", "application/octet-stream")
						w.Header().Set("Content-Disposition", `attachment; filename="different.pdf"`)
						_, _ = io.WriteString(w, payload)
					default:
						t.Errorf("unexpected SDK request %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				})))
			var inputs []string
			b := bot{cfg: fixtureConfig, logger: zap.NewNop(),
				storage: sqlite.NewChannels(store, sqlite.MediaRoots{Images: root}),
				files:   files,
				reply: func(ctx context.Context, in incoming, reply string) error {
					return sendPost(ctx, files.api, in, reply)
				},
				model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
					inputs = append(inputs, messages[len(messages)-1].Content)
					return "fixture reply", nil
				}),
			}
			if tc.wantReaction {
				b.react = func(request context.Context, id string) {
					assert.Equal(t, "om_first", id)
					deadline, ok := request.Deadline()
					assert.True(t, ok)
					assert.LessOrEqual(t, time.Until(deadline), time.Second)
					if tc.downloadFail {
						// A failed reaction attempt must not prevent the download.
						<-request.Done()
						assert.ErrorIs(t, request.Err(), context.DeadlineExceeded)
					}
					reacted.Add(1)
				}
			}
			files.now = func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) }
			if tc.noMention {
				b.cfg.GroupNoMentionChatIDs = []string{tc.chat}
			}
			q := newInbox(ctx, b.cfg, b.turn)
			defer q.close()
			evt := fixtureEvent(t)
			m := evt.Event.Message
			if tc.group {
				fixtureGroup(m)
				m.Content = new(`{"text":"@_user_1 review"}`)
			}
			m.ChatId, m.ParentId = new(tc.chat), new(tc.parent)
			if !tc.group || tc.bareFile {
				m.MessageType, m.Content, m.Mentions = new("file"), new(fileBody), nil
			}
			if tc.post {
				m.MessageType = new("post")
			}
			if tc.body != "" {
				m.Content = new(tc.body)
			}
			if tc.onlyMention {
				m.Content = new(`{"text":"@_user_1"}`)
			}
			if tc.unstructured {
				m.Mentions = nil
			}
			if tc.deny {
				evt.Event.Sender.SenderId.OpenId = new("ou_other")
			}
			if tc.stopBeforeInput {
				in, _ := classifyMessage(b.cfg, evt)
				scope := scopeFor(b.cfg, in)
				bound := bindFeishuFixture(t, b.storage, scope)
				require.NoError(t, bound.History.SetTopicModel(ctx, bound.Key, "fixture/restart", "default"))
				intake, stop := context.WithCancel(ctx)
				defer stop()
				work, _, observe, finish := conversation.ServiceShutdown(intake)
				defer finish()
				interrupted := b
				interrupted.model = fileFixtureResolver{Model: b.model, resolve: func(ref string) (conversation.Model, error) {
					assert.Equal(t, "fixture/restart", ref)
					paths, err := filepath.Glob(filepath.Join(dir, "media", "inbound", "*", "报告.pdf"))
					assert.NoError(t, err)
					assert.Len(t, paths, 1, "stop after the file is staged")
					stop()
					observe()
					return b.model, nil
				}}
				stopping := newInbox(work, b.cfg, interrupted.turn)
				stopping.intake, stopping.observeStop, stopping.restartBot = intake, observe, &interrupted
				defer stopping.close()
				require.NoError(t, interrupted.receiver(stopping)(ctx, evt))
				stopping.workers.Wait()
				require.True(t, conversation.IsShutdown(work))
				assert.Equal(t, 1, downloads)
				assert.Empty(t, inputs)
				assert.Empty(t, replies)

				_, parts, err := bound.MediaBundle(ctx, in.id, "")
				require.NoError(t, err)
				assert.Empty(t, parts)
				own, err := store.Lookup(ctx, feishuIdentity(scope), b.authorizeIdentity)
				require.NoError(t, err)
				history, err := store.History(ctx, own, 0, 1<<63-1, 10)
				require.NoError(t, err)
				assert.Empty(t, history)
				paths, err := filepath.Glob(filepath.Join(dir, "media", "inbound", "*", "报告.pdf"))
				require.NoError(t, err)
				assert.Empty(t, paths, "uncommitted bytes should be cleaned up on graceful shutdown")
			}
			deliver := b.receiver(q)
			var originalPath string
			if tc.directThenQuote {
				parent := fixtureEvent(t)
				pm := parent.Event.Message
				fixtureGroup(pm)
				pm.MessageId, pm.Content, pm.MessageType, pm.Mentions = new("om_parent"), new(fileBody), new("file"), nil
				require.NoError(t, deliver(ctx, parent))
				q.workers.Wait()
				require.Equal(t, 1, downloads)
				require.Len(t, inputs, 1)
				original := pathLine.FindStringSubmatch(inputs[0])
				require.Len(t, original, 2)
				require.NoError(t, json.Unmarshal([]byte(original[1]), &originalPath))
				require.FileExists(t, originalPath)
				if tc.removeOriginal {
					require.NoError(t, os.Remove(originalPath))
				}
				inputs, replies, replyUUIDs = nil, nil, nil
			}
			require.NoError(t, deliver(ctx, evt))
			evt.EventV2Base.Header.EventID = "different_delivery"
			require.NoError(t, deliver(ctx, evt))
			q.workers.Wait()
			require.NoError(t, deliver(ctx, evt))
			q.workers.Wait()
			if tc.wantFile {
				fresh := newInbox(ctx, b.cfg, b.turn)
				defer fresh.close()
				require.NoError(t, b.receiver(fresh)(ctx, evt))
				fresh.workers.Wait()
			}

			wantLookups, wantDownloads := 0, 0
			if tc.wantLookup {
				wantLookups++
			}
			if tc.wantDownload {
				wantDownloads++
			}
			if tc.wantFallback {
				wantDownloads++
			}
			if tc.stopBeforeInput {
				wantLookups++
				wantDownloads++
			}
			assert.Equal(t, wantLookups, lookups)
			if tc.ranged {
				wantDownloads += 2
				assert.Equal(t, []string{"", fmt.Sprintf("bytes=0-%d", resourceRangeSize-1), fmt.Sprintf("bytes=%d-%d", resourceRangeSize, rangeTotal-1)}, ranges)
			}
			assert.Equal(t, wantDownloads, downloads)
			if tc.wantReaction {
				assert.EqualValues(t, 1, reacted.Load(), "never react twice for the same turn")
			}
			wantReplies := 0
			if tc.wantNotice {
				wantReplies++
				require.NotEmpty(t, replies)
				assert.Contains(t, replies[0], fileFailureNotice)
			}
			if tc.wantFile || tc.wantText {
				wantReplies++
			}
			require.Len(t, replies, wantReplies)
			if tc.wantNotice && tc.wantText {
				require.Len(t, replyUUIDs, 2)
				assert.JSONEq(t, richText("fixture reply"), replies[1])
				assert.Equal(t, "d5084c312ad91745717a789c1749aafa", replyUUIDs[1])
				assert.Regexp(t, `^[0-9a-f]{32}$`, replyUUIDs[0])
				assert.NotEqual(t, replyUUIDs[0], replyUUIDs[1])

				in, _ := classifyMessage(b.cfg, evt)
				b.reportFileFailure(ctx, in, true)
				require.Len(t, replyUUIDs, 3)
				assert.Equal(t, replyUUIDs[0], replyUUIDs[2])
				assert.Equal(t, replies[0], replies[2])
			}
			if !tc.wantFile && !tc.wantText {
				assert.Empty(t, inputs)
				entries, err := filepath.Glob(filepath.Join(dir, "media", "inbound", "*", "*"))
				require.NoError(t, err)
				assert.Empty(t, entries)
				if tc.truncatedRange {
					in, _ := classifyMessage(b.cfg, evt)
					bound := bindFeishuFixture(t, b.storage, scopeFor(b.cfg, in))
					_, parts, err := bound.MediaBundle(ctx, in.id, "")
					require.NoError(t, err)
					assert.Empty(t, parts)
				}
				return
			}
			require.Len(t, inputs, 1)
			if tc.wantText {
				assert.Contains(t, inputs[0], "review")
				assert.NotContains(t, inputs[0], "本地路径")
				return
			}
			matches := pathLine.FindStringSubmatch(inputs[0])
			require.Len(t, matches, 2)
			var path string
			require.NoError(t, json.Unmarshal([]byte(matches[1]), &path))
			name := "报告.pdf"
			if tc.body != "" && !tc.post {
				name = "archive.zip"
			}
			assert.Contains(t, inputs[0], "文件名："+fmt.Sprintf("%q", name))
			assert.NotContains(t, inputs[0], payload)
			if tc.ranged {
				f, err := os.Open(path)
				require.NoError(t, err)
				defer f.Close()
				info, err := f.Stat()
				require.NoError(t, err)
				assert.EqualValues(t, rangeTotal, info.Size())
				var boundary [5]byte
				_, err = f.ReadAt(boundary[:], resourceRangeSize-1)
				require.NoError(t, err)
				assert.Equal(t, "\x00tail", string(boundary[:]))
			} else {
				content, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, payload, string(content))
			}
			if tc.wantReuse {
				assert.Equal(t, originalPath, path)
			} else if tc.wantFallback {
				assert.NotEqual(t, originalPath, path)
			}
			ref, err := filepath.Rel(dir, path)
			require.NoError(t, err)
			stored := regexp.QuoteMeta(name)
			if tc.post || tc.wantFallback {
				ext := filepath.Ext(name)
				stored = regexp.QuoteMeta(strings.TrimSuffix(name, ext)) + `-[a-f0-9]{32}` + regexp.QuoteMeta(ext)
			}
			assert.Regexp(t, `^media/inbound/[0-9]{6}_[0-9]{6}/`+stored+`$`, filepath.ToSlash(ref))

			in, _ := classifyMessage(b.cfg, evt)
			own, err := store.Lookup(ctx, feishuIdentity(scopeFor(b.cfg, in)), b.authorizeIdentity)
			require.NoError(t, err)
			_, parts, err := bindFeishuFixture(t, b.storage, scopeFor(b.cfg, in)).MediaBundle(ctx, "om_first", "")
			require.NoError(t, err)
			require.Len(t, parts, 1)
			require.NotNil(t, parts[0].FileRef)
			assert.Equal(t, filepath.ToSlash(ref), *parts[0].FileRef)
			history, err := store.History(ctx, own, 0, 1<<63-1, 10)
			require.NoError(t, err)
			if tc.directThenQuote {
				require.Len(t, history, 2)
				history = history[1:]
			}
			require.Len(t, history, 1)
			if tc.group && !tc.post && !tc.bareFile {
				if !tc.onlyMention {
					assert.True(t, strings.HasPrefix(inputs[0], "review\n\n"))
				}
				require.NotEmpty(t, history[0].Steps)
				wantMetadata := `{"native_reply_id":"om_parent"}`
				if !tc.onlyMention {
					wantMetadata = `{"native_reply_id":"om_parent","authored":{"message_id":"om_first","text":"review"}}`
				}
				assert.JSONEq(t, wantMetadata, string(history[0].Steps[0].Metadata))
			}
			current := bindFeishuFixture(t, b.storage, scopeFor(b.cfg, in))
			require.NoError(t, current.CheckAttachment(ctx, "om_first", 0))
			other := scopeFor(b.cfg, incoming{chat: "oc_other", privateAuthorized: true})
			bound := bindFeishuFixture(t, b.storage, other)
			_, foreign, err := bound.MediaBundle(ctx, "om_first", "")
			require.NoError(t, err)
			assert.Empty(t, foreign)
			assert.ErrorIs(t, bound.CheckAttachment(ctx, "om_first", 0), sqlite.ErrNotFound)
			legacyDir := filepath.Join(dir, sqlite.Filename+".media")
			require.NoDirExists(t, legacyDir)
			if tc.removeParent != "" {
				require.NoError(t, os.RemoveAll(filepath.Join(dir, tc.removeParent)))
				require.Error(t, current.CheckAttachment(ctx, "om_first", 0))
				require.NoDirExists(t, filepath.Join(dir, tc.removeParent))

				wantSource = "om_second"
				m.MessageId = new(wantSource)
				m.Content = new(`{"file_key":"file_v3_fixture","file_name":"next.pdf"}`)
				evt.EventV2Base.Header.EventID = "second_delivery"
				require.NoError(t, deliver(ctx, evt))
				q.workers.Wait()
				require.Len(t, inputs, 2)
				assert.Equal(t, wantDownloads+1, downloads)
				require.NoError(t, current.CheckAttachment(ctx, wantSource, 0))
				assert.ErrorIs(t, bound.CheckAttachment(ctx, wantSource, 0), sqlite.ErrNotFound)
				assert.Error(t, current.CheckAttachment(ctx, "om_first", 0))
				_, err := bound.ClaimInbound(ctx, filepath.ToSlash(ref))
				require.ErrorIs(t, err, os.ErrExist)
				second := pathLine.FindStringSubmatch(inputs[1])
				require.Len(t, second, 2)
				require.NoError(t, json.Unmarshal([]byte(second[1]), &path))
				nextRef, err := filepath.Rel(dir, path)
				require.NoError(t, err)
				assert.Regexp(t, `^media/inbound/[0-9]{6}_[0-9]{6}/next\.pdf$`, filepath.ToSlash(nextRef))
				content, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, payload, string(content))
				assert.NoDirExists(t, legacyDir)
			}
		})
	}
}

type fileFixtureResolver struct {
	conversation.Model
	resolve func(string) (conversation.Model, error)
}

func (m fileFixtureResolver) ResolveTopicModel(ref, _ string) (conversation.Model, error) {
	return m.resolve(ref)
}

func TestFeishuFileTokenCacheTTL(t *testing.T) {
	for _, tc := range []struct {
		expireSeconds int
		want          time.Duration
	}{
		{7200, 119 * time.Minute},
		{60, 30 * time.Second},
		{1, 500 * time.Millisecond},
	} {
		assert.Equal(t, tc.want, fileTokenCacheTTL(tc.expireSeconds), "expiry: %d s", tc.expireSeconds)
	}
}

func TestFeishuFileHTTPSizeBounds(t *testing.T) {
	const limit int64 = 1_000_000_000
	for _, tc := range []struct {
		name   string
		length int64
	}{
		{name: "at the declared limit", length: limit},
		{name: "over the declared limit", length: limit + 1},
		{name: "unknown length", length: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return fixtureResponse(http.StatusOK, syntheticImageToken), nil
				}
				return &http.Response{StatusCode: http.StatusOK, ContentLength: tc.length,
					Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ab"))}, nil
			}))
			files := newFileIngress(fixtureConfig, "https://feishu.example.invalid", client)
			files.slots <- struct{}{}
			resp, err := files.openFile(t.Context(), "om_parent", "file_v3_fixture")
			if tc.length > limit {
				require.ErrorIs(t, err, errFileDownloadLimit)
				require.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			defer resp.Body.Close()
			body, ok := resp.Body.(*imageDownloadBody)
			require.True(t, ok)
			require.Equal(t, limit, body.remaining)
			if tc.length < 0 {
				// Exercise the last byte and the over-limit probe without reading 1 GB.
				body.remaining = 1
				data, err := io.ReadAll(body)
				assert.Equal(t, "a", string(data))
				require.ErrorIs(t, err, errFileDownloadLimit)
			}
		})
	}
}

func TestFeishuFileHTTPBounds(t *testing.T) {
	for _, tc := range []struct {
		path    string
		timeout time.Duration
	}{
		{"/open-apis/im/v1/messages/om_parent", 15 * time.Second},
		{"/open-apis/im/v1/messages/om_parent/resources/file_v3_fixture?type=file", 3 * time.Minute},
	} {
		t.Run(tc.path, func(t *testing.T) {
			client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					return fixtureResponse(http.StatusOK, syntheticImageToken), nil
				}
				deadline, ok := r.Context().Deadline()
				assert.True(t, ok)
				assert.WithinDuration(t, time.Now().Add(tc.timeout), deadline, 5*time.Second)
				assert.Equal(t, "feishu.example.invalid", r.URL.Host)
				w := httptest.NewRecorder()
				w.Header().Set("Location", "https://redirect.example.invalid")
				w.WriteHeader(http.StatusFound)
				return w.Result(), nil
			}))
			if strings.Contains(tc.path, "/resources/") {
				files := newFileIngress(fixtureConfig, "https://feishu.example.invalid", client)
				files.slots <- struct{}{}
				_, err := files.openFile(t.Context(), "om_parent", "file_v3_fixture")
				require.ErrorIs(t, err, errFileUnavailable)
				return
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://feishu.example.invalid"+tc.path, nil)
			require.NoError(t, err)
			_, err = client.Do(req)
			require.ErrorIs(t, err, errFileUnavailable)
		})
	}
}

func TestFeishuFileStreamsBeforeEOF(t *testing.T) {
	for _, outcome := range []string{"complete", "body error", "canceled"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := t.TempDir()
			t.Setenv("TMPDIR", t.TempDir())
			store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
			require.NoError(t, err)
			defer store.Close()
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()

			waiting, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			const first, last = "first chunk", " and remainder"
			client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					return fixtureResponse(http.StatusOK, syntheticImageToken), nil
				}
				step := 0
				return &http.Response{
					StatusCode: http.StatusOK, ContentLength: -1,
					Header: http.Header{"Content-Type": {"application/octet-stream"}},
					Body: fileFixtureBody{
						read: func(p []byte) (int, error) {
							step++
							switch step {
							case 1:
								return copy(p, first), nil
							case 2:
								close(waiting)
								select {
								case <-r.Context().Done():
									return 0, r.Context().Err()
								case <-release:
								}
								if outcome == "body error" {
									return 0, io.ErrUnexpectedEOF
								}
								return copy(p, last), nil
							default:
								return 0, io.EOF
							}
						},
						closed: closed,
					},
				}, nil
			}))
			b := bot{cfg: fixtureConfig, logger: zap.NewNop(),
				storage: sqlite.NewChannels(store, sqlite.MediaRoots{Images: root}),
				files:   newFileIngress(fixtureConfig, "https://feishu.example.invalid", client),
				reply:   func(context.Context, incoming, string) error { return nil },
				model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
					return "fixture reply", nil
				}),
			}
			evt := fixtureEvent(t)
			evt.Event.Message.MessageType = new("file")
			evt.Event.Message.Content = new(`{"file_key":"file_v3_fixture","file_name":"stream.pdf"}`)
			in, ok := accept(b.cfg, evt)
			require.True(t, ok)
			bound := bindFeishuFixture(t, b.storage, scopeFor(b.cfg, in))
			q := newInbox(ctx, b.cfg, b.turn)
			defer func() {
				cancel()
				q.close()
			}()
			require.NoError(t, b.receiver(q)(ctx, evt))
			done := make(chan struct{})
			go func() {
				q.workers.Wait()
				close(done)
			}()
			select {
			case <-waiting:
			case <-done:
				t.Fatal("download ended before the second read")
			case <-time.After(5 * time.Second):
				t.Fatal("download did not reach the second read")
			}

			pattern := filepath.Join(dir, "media", "inbound", "*")
			partials, err := filepath.Glob(filepath.Join(os.TempDir(), "flashclaw", "tmp_*"))
			require.NoError(t, err)
			require.Len(t, partials, 1)
			require.True(t, generatedid.Valid(generatedid.TempFile, filepath.Base(partials[0])))
			bytes, err := os.ReadFile(partials[0])
			require.NoError(t, err)
			require.Equal(t, first, string(bytes))
			destinations, err := filepath.Glob(pattern)
			require.NoError(t, err)
			require.Len(t, destinations, 1)
			entries, err := os.ReadDir(destinations[0])
			require.NoError(t, err)
			require.Empty(t, entries)
			final := filepath.Join(destinations[0], "stream.pdf")
			require.NoFileExists(t, final)
			_, parts, err := bound.MediaBundle(ctx, in.id, "")
			require.NoError(t, err)
			require.Empty(t, parts)

			if outcome == "canceled" {
				cancel()
			} else {
				close(release)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("download did not finish after the stream was released")
			}
			select {
			case <-closed:
			default:
				t.Fatal("response body was left open")
			}

			require.NoFileExists(t, partials[0])
			_, parts, err = bound.MediaBundle(t.Context(), in.id, "")
			require.NoError(t, err)
			if outcome == "complete" {
				require.Len(t, parts, 1)
				bytes, err := os.ReadFile(final)
				require.NoError(t, err)
				require.Equal(t, first+last, string(bytes))
			} else {
				require.Empty(t, parts)
				require.NoFileExists(t, final)
			}
		})
	}
}

type fileFixtureBody struct {
	read   func([]byte) (int, error)
	closed chan struct{}
}

func (b fileFixtureBody) Read(p []byte) (int, error) { return b.read(p) }

func (b fileFixtureBody) Close() error {
	close(b.closed)
	return nil
}

func TestFeishuOrdinaryFileFallsBackToRanges(t *testing.T) {
	for _, tc := range []struct {
		name, contentRange, body string
		status                   int
		want                     error
	}{
		{"complete", "bytes 0-3/4", "data", http.StatusPartialContent, nil},
		{"missing bytes", "bytes 0-3/4", "bad", http.StatusPartialContent, io.ErrUnexpectedEOF},
		{"wrong status", "bytes 0-3/4", "data", http.StatusOK, errResourceRange},
		{"over limit", "bytes 0-31999999/1000000001", "", http.StatusPartialContent, errFileDownloadLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			files := newFileIngress(fixtureConfig, "https://feishu.example.invalid", newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					return fixtureResponse(http.StatusOK, syntheticImageToken), nil
				}
				assert.Equal(t, "/open-apis/im/v1/messages/om_parent/resources/file_v3_fixture", r.URL.Path)
				assert.Equal(t, "file", r.URL.Query().Get("type"))
				assert.Equal(t, "Bearer synthetic-token", r.Header.Get("Authorization"))
				rangeHeader := r.Header.Get("Range")
				requests = append(requests, rangeHeader)
				if rangeHeader == "" {
					return fixtureResponse(http.StatusBadRequest, `{"code":234037,"msg":"fixture"}`), nil
				}
				return &http.Response{StatusCode: tc.status, ContentLength: -1, Header: http.Header{"Content-Range": {tc.contentRange}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})))
			files.slots <- struct{}{}
			resp, err := files.openFile(t.Context(), "om_parent", "file_v3_fixture")
			require.Equal(t, []string{"", "bytes=0-31999999"}, requests)
			if tc.want == errFileDownloadLimit || tc.want == errResourceRange {
				require.ErrorIs(t, err, tc.want)
				require.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			defer resp.Body.Close()
			require.EqualValues(t, 4, resp.ContentLength)
			body, err := io.ReadAll(resp.Body)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.body, string(body))
			}
		})
	}
}
