package conversation

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeliveryReviewRequiresCurrentSnapshotAndExactPrivateDecision(t *testing.T) {
	later := []LaterDeliveryInput{{TurnID: 3, Authored: AuthoredInput{MessageID: "12", Text: "What's the version?"}}}
	review := NewDeliveryReview(later)
	require.NotNil(t, review)
	assert.True(t, review.Matches(later))
	later[0].Authored.Text = "Don't send."
	assert.False(t, review.Matches(later), "a correction after model dispatch must invalidate the decision")
	assert.False(t, review.Matches(nil))
	assert.Contains(t, review.evidence(), "What's the version?")
	assert.NotContains(t, review.evidence(), "Don't send.")

	const reply = "Report ready."
	other := NewDeliveryReview(later)
	for _, tc := range []struct {
		name, input string
		allow       bool
	}{
		{name: "exact", input: review.line + "\n" + reply, allow: true},
		{name: "missing", input: reply},
		{name: "stale", input: other.line + "\n" + reply},
		{name: "quoted", input: "> " + review.line + "\n" + reply},
		{name: "duplicate", input: review.line + "\n" + reply + "\n" + review.line},
		{name: "not first", input: reply + "\n" + review.line},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visible, allow := review.FilterReply(tc.input)
			assert.Equal(t, tc.allow, allow)
			assert.Equal(t, reply, visible)
		})
	}
}
