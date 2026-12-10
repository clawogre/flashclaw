package feishu

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuestionMessagesUseSeparateDeadlines(t *testing.T) {
	const latency = 2 * time.Second
	for _, tc := range []struct {
		name       string
		cancelPost bool
		turnLimit  time.Duration
	}{
		{name: "each request gets its own budget"},
		{name: "turn deadline interrupts the card", turnLimit: 3 * time.Second},
		{name: "turn cancellation before the card", cancelPost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.turnLimit != 0 {
					var cancelLimit context.CancelFunc
					ctx, cancelLimit = context.WithTimeout(ctx, tc.turnLimit)
					defer cancelLimit()
				}
				start := time.Now()
				var sent []string
				id, err := sendQuestionMessages(ctx, "oc_private", "om_src", "key", "body", "buttons",
					func(req context.Context, key, kind, content string) (string, string, error) {
						sent = append(sent, kind)
						select {
						case <-time.After(latency):
						case <-req.Done():
							return "", "", req.Err()
						}
						if kind == "post" {
							assert.Equal(t, "key:post", key)
							assert.Equal(t, "body", content)
							if tc.cancelPost {
								cancel()
							}
							return "om_body", "oc_private", nil
						}
						assert.Equal(t, "key", key)
						assert.Equal(t, "buttons", content)
						return "om_card", "oc_private", nil
					})
				switch {
				case tc.cancelPost:
					require.Error(t, err)
					assert.Empty(t, id)
					assert.Equal(t, []string{"post"}, sent)
				case tc.turnLimit != 0:
					require.Error(t, err)
					assert.Empty(t, id)
					assert.Equal(t, tc.turnLimit, time.Since(start))
					assert.Equal(t, []string{"post", "interactive"}, sent)
				default:
					require.NoError(t, err)
					assert.Equal(t, "om_card", id)
					assert.Equal(t, 2*latency, time.Since(start))
					assert.Equal(t, []string{"post", "interactive"}, sent)
				}
			})
		})
	}
}
