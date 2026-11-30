package telegram

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestServeTurnHasNoInternalDeadlineAndHonorsShutdown(t *testing.T) {
	for _, finish := range []bool{true, false} {
		name := "shutdown"
		if finish {
			name = "successful long turn"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				answers := make(chan struct{}, 1)
				client := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					result := "true"
					switch {
					case strings.HasSuffix(r.URL.Path, "/setMessageReaction"), strings.HasSuffix(r.URL.Path, "/sendChatAction"):
					case strings.HasSuffix(r.URL.Path, "/sendRichMessage"):
						answers <- struct{}{}
						result = "{\"message_id\":2}"
					default:
						t.Errorf("unexpected method: %s", r.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{\"ok\":true,\"result\":" + result + "}"))}, nil
				})}
				b, err := bot.New("100:lifetime", bot.WithSkipGetMe(), bot.WithServerURL("https://bot-api.invalid"), bot.WithHTTPClient(time.Second, client))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started, release := make(chan struct{}), make(chan struct{})
				stopped := make(chan error, 1)
				provider := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					if d, ok := ctx.Deadline(); ok {
						t.Errorf("unexpected whole-turn deadline: %v", d)
					}
					close(started)
					select {
					case <-release:
						return "long turn completed", nil
					case <-ctx.Done():
						stopped <- ctx.Err()
						return "", ctx.Err()
					}
				})
				history := &summaryTurnHistory{saved: make(chan conversation.Turn, 1)}
				queue := make(chan incoming, 1)
				queue <- incoming{messageID: 1, text: "wait"}
				done := make(chan struct{})
				go func() {
					defer close(done)
					serve(ctx, b, conversation.Key{ChatID: 1}, queue, provider, history, zap.NewNop(), nil, nil)
				}()
				<-started
				time.Sleep(3 * time.Minute) // Virtual time, beyond all former turn deadlines.
				select {
				case err := <-stopped:
					t.Fatalf("turn ended early: %v", err)
				default:
				}
				if finish {
					close(release)
					synctest.Wait()
					if len(history.saved) != 1 || len(answers) != 1 {
						t.Fatal("long turn did not save and send one reply")
					}
				} else {
					cancel()
					<-done
					if err := <-stopped; err != context.Canceled || len(history.saved) != 0 || len(answers) != 0 {
						t.Fatalf("shutdown should cancel without finishing or replying: %v", err)
					}
				}
				cancel()
				<-done
			})
		})
	}
}
