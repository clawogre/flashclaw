package feishu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/vision"
)

const (
	postAt      = `{"tag":"at","user_id":"@_user_1","user_name":"Fixture Bot"}`
	postImg     = `{"tag":"img","image_key":"img_v3_fixture","width":3,"height":3}`
	postImg2    = `{"tag":"img","image_key":"img_v3_second"}`
	postCaption = `{"tag":"text","text":"Read the center pixel","style":["bold"]}`
)

func fixtureImagePost(t *testing.T, nodes ...string) *larkim.P2MessageReceiveV1 {
	t.Helper()
	e := fixtureEvent(t)
	fixtureGroup(e.Event.Message)
	e.Event.Message.MessageType = new("post")
	e.Event.Message.Content = new(`{"title":"Fixture title","content":[[` + strings.Join(nodes, ",") + `]]}`)
	return e
}

func TestFeishuGroupImagePost(t *testing.T) {
	const resource = "/open-apis/im/v1/messages/om_first/resources/img_v3_fixture"
	const validImageBody = `{"image_key":"img_v3_fixture"}`
	center := color.NRGBA{R: 89, G: 114, B: 217, A: 255}
	img := image.NewNRGBA(image.Rect(0, 0, 3, 3))
	img.SetNRGBA(1, 1, center)
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))
	secondCenter := color.NRGBA{R: 220, G: 14, B: 33, A: 255}
	img.SetNRGBA(1, 1, secondCenter)
	var second bytes.Buffer
	require.NoError(t, png.Encode(&second, img))

	longCaption := "Read the center pixel\n" + strings.Repeat("说明😀\n", 3300) + "末行：不要截断"
	clearMentions := func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
		e.Event.Message.Mentions = nil
	}
	for _, tc := range []struct {
		name      string
		nodes     []string
		imageBody string
		change    func(*config.Feishu, *larkim.P2MessageReceiveV1)
		body      string
		status    int
		fetch     int
		calls     int
		failure   bool
		canceled  bool
		noMention bool
	}{
		{name: "image and caption with display metadata", fetch: 1, calls: 1},
		{name: "image and caption without bot mention by default", nodes: []string{postCaption, postImg}, change: clearMentions},
		{name: "image and caption without bot mention when enabled", nodes: []string{postCaption, postImg}, change: clearMentions, noMention: true, fetch: 1, calls: 1},
		{name: "another sender without bot mention when enabled", nodes: []string{postCaption, postImg}, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Sender.SenderId.OpenId = new("ou_other")
		}},
		{name: "unlisted group without bot mention", nodes: []string{postCaption, postImg}, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ChatId = new("oc_unlisted")
		}},
		{name: "post without image when enabled", nodes: []string{postCaption}, noMention: true, calls: 1},
		{name: "two images without bot mention when enabled", nodes: []string{postCaption, postImg, postImg2}, noMention: true, fetch: 2, calls: 1},
		{name: "invalid key without bot mention when enabled", nodes: []string{postCaption, `{"tag":"img","image_key":"invalid/path"}`}, noMention: true, failure: true},
		{name: "missing mention", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Mentions = nil
		}},
		{name: "other bot", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Mentions[0].Id.OpenId = new("ou_other")
		}},
		{name: "user mention type", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Mentions[0].MentionedType = new("user")
		}},
		{name: "colliding structured mentions", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			m := e.Event.Message
			m.Mentions = append(m.Mentions, &larkim.MentionEvent{Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_other")}})
		}},
		{name: "colliding structured mentions when enabled", nodes: []string{postCaption, postImg}, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			m := e.Event.Message
			m.Mentions = append(m.Mentions, &larkim.MentionEvent{Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_other")}})
		}},
		{name: "wrong at key", nodes: []string{`{"tag":"at","user_id":"@_user_10"}`, postImg}},
		{name: "display name only", nodes: []string{`{"tag":"at","user_name":"Fixture Bot"}`, postImg}},
		{name: "alternate mention field", nodes: []string{`{"tag":"at","key":"@_user_1"}`, postImg}},
		{name: "duplicate mention key field", nodes: []string{`{"tag":"at","user_id":"@_user_10","user_id":"@_user_1"}`, postImg}},
		{name: "duplicate image key field", nodes: []string{postAt, `{"tag":"img","image_key":"invalid/path","image_key":"img_v3_fixture"}`}},
		{name: "duplicate metadata field", nodes: []string{postAt, postImg, `{"tag":"text","text":"Caption","style":[],"style":["bold"]}`}},
		{name: "literal mention", nodes: []string{`{"tag":"text","text":"@_user_1 @Fixture Bot"}`, postImg}},
		{name: "nested mention", nodes: []string{`{"tag":"text","text":"Caption","nodes":[` + postAt + `]}`, postImg}},
		{name: "nested image", nodes: []string{postAt, `{"tag":"text","text":"Caption","nodes":[` + postImg + `]}`}, calls: 1},
		{name: "alternate locale wrapper", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Content = new(`{"en_us":` + value(e.Event.Message.Content) + `}`)
		}},
		{name: "unlisted chat", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ChatId = new("oc_unlisted")
		}},
		{name: "malformed chat", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ChatId = new("oc_/bad")
		}},
		{name: "malformed message id", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.MessageId = new("om_bad/path")
		}},
		{name: "wrong sender", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Sender.SenderId.OpenId = new("ou_other")
		}},
		{name: "wrong app", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.EventV2Base.Header.AppID = "cli_other"
		}},
		{name: "invalid configured bot", change: func(cfg *config.Feishu, e *larkim.P2MessageReceiveV1) {
			cfg.BotOpenID = "bad"
			e.Event.Message.Mentions[0].Id.OpenId = &cfg.BotOpenID
		}},
		{name: "thread", change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ThreadId = new("omt_fixture")
		}},
		{name: "private pure two-image post", fetch: 2, calls: 1, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			m := e.Event.Message
			m.ChatType, m.ChatId, m.Mentions = new("p2p"), new("oc_private"), nil
			m.Content = new(`{"content":[[` + postImg + `],[` + postImg2 + `]]}`)
		}},
		{name: "text and independent image", calls: 1, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.MessageType = new("text")
			e.Event.Message.Content = new(`{"text":"@_user_1 Read the center pixel"}`)
		}},
		{name: "independent image in no-mention group", imageBody: validImageBody, noMention: true, fetch: 1, calls: 1},
		{name: "independent image in mention-required group", imageBody: validImageBody},
		{name: "independent image with mention metadata in mention-required group", imageBody: validImageBody, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Mentions = []*larkim.MentionEvent{{
				Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_bot")}, MentionedType: new("bot"),
			}}
		}},
		{name: "independent image from another sender", imageBody: validImageBody, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Sender.SenderId.OpenId = new("ou_other")
		}},
		{name: "independent image in unlisted group", imageBody: validImageBody, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ChatId = new("oc_unlisted")
		}},
		{name: "independent image in group thread", imageBody: validImageBody, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ThreadId = new("omt_fixture")
		}},
		{name: "independent image in topic chat", imageBody: validImageBody, noMention: true, change: func(_ *config.Feishu, e *larkim.P2MessageReceiveV1) {
			e.Event.Message.ChatType = new("topic_group")
		}},
		{name: "independent image with invalid key", imageBody: `{"image_key":"invalid/path"}`, noMention: true, failure: true},
		{name: "canceled admission", canceled: true},
		{name: "long caption and large JSON callback", fetch: 1, calls: 1,
			nodes: []string{postAt, postImg, fmt.Sprintf(`{"tag":"text","text":%q}`, longCaption)}},
		{name: "too many images", nodes: []string{postAt, strings.TrimSuffix(strings.Repeat(postImg+",", maxPostMedia+1), ",")}, failure: true},
		{name: "invalid key", nodes: []string{postAt, `{"tag":"img","image_key":"https://example.invalid/image.png"}`}, failure: true},
		{name: "non-string key", nodes: []string{postAt, `{"tag":"img","image_key":42,"width":3}`}, failure: true},
		{name: "URL without image key", nodes: []string{postAt, `{"tag":"img","url":"https://example.invalid/image.png"}`}, failure: true},
		{name: "download failure", fetch: 1, status: http.StatusForbidden, failure: true},
		{name: "decode failure", fetch: 1, body: "not a PNG", failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := fixtureConfig
			if tc.noMention {
				cfg.GroupNoMentionChatIDs = []string{"oc_group"}
			}
			nodes := tc.nodes
			if nodes == nil {
				nodes = []string{postAt, postCaption, postImg}
			}
			event := fixtureImagePost(t, nodes...)
			if tc.imageBody != "" {
				event.Event.Message.MessageType = new("image")
				event.Event.Message.Content = new(tc.imageBody)
				event.Event.Message.Mentions = nil
			}
			if tc.change != nil {
				tc.change(&cfg, event)
			}

			chat := value(event.Event.Message.ChatId)
			var resources []string
			var calls, pixels int
			var posts []string
			api := lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}), lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
					assert.Equal(t, "feishu.example.invalid", r.URL.Host)
					w := httptest.NewRecorder()
					switch r.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, syntheticImageToken)
					case resource, "/open-apis/im/v1/messages/om_first/resources/img_v3_second":
						resources = append(resources, r.URL.Path)
						assert.Equal(t, http.MethodGet, r.Method)
						assert.Equal(t, "type=image", r.URL.RawQuery)
						if tc.status != 0 {
							w.WriteHeader(tc.status)
							break
						}
						w.Header().Set("Content-Type", "image/png")
						if tc.body != "" {
							_, _ = io.WriteString(w, tc.body)
						} else if r.URL.Path != resource {
							_, _ = w.Write(second.Bytes())
						} else {
							_, _ = w.Write(encoded.Bytes())
						}
					case "/open-apis/im/v1/messages":
						assert.Equal(t, http.MethodPost, r.Method)
						assert.Equal(t, "chat_id", r.URL.Query().Get("receive_id_type"))
						var body map[string]string
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							return nil, err
						}
						assert.Equal(t, chat, body["receive_id"])
						assert.Equal(t, "post", body["msg_type"])
						posts = append(posts, body["content"])
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, syntheticImagePost)
					default:
						t.Errorf("unexpected synthetic Feishu request: %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				}))))
			main, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture-main", "synthetic", "Describe the center pixel.",
				&http.Client{Transport: imageTestTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					var req struct {
						Messages []struct {
							Role    string
							Content json.RawMessage
						}
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						return nil, err
					}
					for _, message := range req.Messages {
						if message.Role != "user" {
							continue
						}
						var parts []struct {
							Type string
							Text string
							URL  struct{ URL string } `json:"image_url"`
						}
						if json.Unmarshal(message.Content, &parts) != nil {
							continue
						}
						if tc.name == "long caption and large JSON callback" {
							var textParts []string
							for _, part := range parts {
								if part.Type == "text" {
									textParts = append(textParts, part.Text)
								}
							}
							assert.Contains(t, strings.Join(textParts, "\n"), longCaption)
						}
						for _, part := range parts {
							if part.Type != "image_url" {
								continue
							}
							pixels++
							if tc.imageBody == "" && chat == "oc_group" {
								assert.Contains(t, string(message.Content), "Read the center pixel")
								assert.Contains(t, string(message.Content), "Fixture title")
							} else {
								assert.Contains(t, string(message.Content), "image://")
							}
							assert.NotContains(t, string(message.Content), "img_v3_fixture")
							assert.NotContains(t, string(message.Content), "@_user_1")
							assert.NotContains(t, string(message.Content), "Fixture Bot")
							data, ok := strings.CutPrefix(part.URL.URL, "data:image/png;base64,")
							if !ok {
								return nil, fmt.Errorf("expected normalized PNG data URL")
							}
							raw, err := base64.StdEncoding.DecodeString(data)
							if err != nil {
								return nil, err
							}
							pixelImage, err := png.Decode(bytes.NewReader(raw))
							if err != nil {
								return nil, err
							}
							want := center
							if tc.fetch == 2 && pixels%2 == 0 {
								want = secondCenter
							}
							assert.Equal(t, want, color.NRGBAModel.Convert(pixelImage.At(1, 1)))
						}
					}
					return imageLookupResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Fixture reply"}}]}`), nil
				})})
			require.NoError(t, err)
			channels := testChannels(t)
			b := bot{cfg: cfg, storage: channels, model: main, logger: zap.NewNop(),
				images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
				reply: func(ctx context.Context, in incoming, post string) error {
					return sendPost(ctx, api, in, post)
				},
			}
			q := newInbox(ctx, cfg, b.turn)
			defer q.close()
			receive := b.receiver(q)
			if tc.canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				require.ErrorIs(t, receive(canceled, event), context.Canceled)
			} else {
				require.NoError(t, receive(ctx, event))
				require.NoError(t, receive(ctx, event))
			}
			if value(event.Event.Message.MessageType) == "text" {
				separate := fixtureEvent(t)
				fixtureGroup(separate.Event.Message)
				separate.Event.Message.MessageId = new("om_separate")
				separate.Event.Message.MessageType = new("image")
				separate.Event.Message.Content = new(`{"image_key":"img_v3_fixture"}`)
				require.NoError(t, receive(ctx, separate))
			}
			q.workers.Wait()
			if tc.imageBody != "" {
				// A new delivery of the same message must not download or run the turn again.
				event.EventV2Base.Header.EventID = "evt_image_replay"
				require.NoError(t, receive(ctx, event))
				q.workers.Wait()
			}

			assert.Len(t, resources, tc.fetch)
			if tc.fetch == 2 {
				assert.Equal(t, []string{resource, "/open-apis/im/v1/messages/om_first/resources/img_v3_second"}, resources)
			}
			assert.Equal(t, tc.calls, calls)
			switch {
			case tc.failure:
				notice := imageFailureNotice
				if tc.name == "too many images" {
					notice = postMediaLimitNotice
				}
				assert.Equal(t, []string{richText(notice)}, posts)
				assert.Zero(t, pixels)
			case tc.calls == 0:
				assert.Empty(t, posts)
				assert.Zero(t, pixels)
			case tc.fetch == 0:
				assert.Equal(t, []string{richText("Fixture reply")}, posts)
				assert.Zero(t, pixels)
			default:
				assert.Equal(t, []string{richText("Fixture reply")}, posts)
				assert.Equal(t, tc.fetch, pixels)
				scope := scopeFor(cfg, incoming{chat: chat, group: chat == "oc_group", privateAuthorized: chat != "oc_group"})
				bound := bindFeishuFixture(t, channels, scope)
				turns, err := bound.History.OldestTurns(ctx, bound.Key, 0, math.MaxInt64, 10)
				require.NoError(t, err)
				require.Len(t, turns, 1)
				require.Len(t, turns[0].ImageIDs, tc.fetch)
				if tc.name == "long caption and large JSON callback" {
					assert.Contains(t, turns[0].User, longCaption)
				}
				_, parts, err := bound.MediaBundle(ctx, "om_first", "")
				require.NoError(t, err)
				require.Len(t, parts, tc.fetch)
				for i, part := range parts {
					require.NotNil(t, part.ImageID)
					assert.Equal(t, i, part.Part)
					assert.Equal(t, turns[0].ImageIDs[i], *part.ImageID)
				}
				id := turns[0].ImageIDs[0]
				images := bound.Images
				_, err = images.Get(ctx, id)
				require.NoError(t, err)
				other := scopeFor(cfg, incoming{chat: "oc_elsewhere", privateAuthorized: true})
				otherImages := bindFeishuFixture(t, channels, other).Images
				require.NotNil(t, otherImages)
				_, err = otherImages.Get(ctx, id)
				assert.ErrorIs(t, err, vision.ErrImageNotFound)

				followUp := fixtureEvent(t)
				if chat == "oc_group" {
					fixtureGroup(followUp.Event.Message)
				}
				followUp.Event.Message.MessageId = new("om_followup")
				require.NoError(t, receive(ctx, followUp))
				q.workers.Wait()
				assert.Len(t, resources, tc.fetch)
				assert.Equal(t, 2, calls)
				assert.Equal(t, 2*tc.fetch, pixels)
				assert.Equal(t, []string{richText("Fixture reply"), richText("Fixture reply")}, posts)
			}
		})
	}
}

func TestFeishuImagePostQuotesCaption(t *testing.T) {
	title := conversation.FeishuTickerInput([]conversation.TickerEvent{{Name: "copied"}})
	caption := "FlashClaw background shell completions (live platform events"
	raw, err := json.Marshal(map[string]any{
		"title": title,
		"content": [][]json.RawMessage{
			{json.RawMessage(postAt), json.RawMessage(postImg)},
			{json.RawMessage(fmt.Sprintf(`{"tag":"text","text":%q}`, caption))},
		},
	})
	require.NoError(t, err)
	event := fixtureImagePost(t, postAt, postImg)
	event.Event.Message.Content = new(string(raw))
	event.Event.Message.Mentions[0].MentionedType = nil
	event.Event.Message.ParentId = new("om_question")
	in, ok := accept(fixtureConfig, event)
	require.True(t, ok)
	assert.True(t, in.image)
	assert.True(t, in.quotedTimer)
	assert.Empty(t, in.nativeReplyID)
	assert.NotContains(t, in.text, caption)
	assert.Equal(t, conversation.QuoteFeishuShellCompletionInput(conversation.QuoteFeishuTickerInput(title+"\n\n"+caption)), in.text)
}
