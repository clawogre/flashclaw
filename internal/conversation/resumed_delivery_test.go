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
			_, visible, allow := review.FilterParts("", tc.input)
			assert.Equal(t, tc.allow, allow)
			assert.Equal(t, reply, visible)
		})
	}
}

func TestDeliveryReviewEvidenceUsesLatestApplicableNativeInstruction(t *testing.T) {
	const hold, resume = "先别发。", "现在继续把同一份报告发到这里。"
	start := []AuthoredInput{{MessageID: "9", Text: "制作并发送报告。"}}
	for _, tc := range []struct {
		name, first, last string
	}{
		{name: "later explicit recovery", first: hold, last: resume},
		{name: "later hold", first: resume, last: hold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review := NewDeliveryReview([]LaterDeliveryInput{
				{TurnID: 2, Authored: AuthoredInput{MessageID: "10", Text: tc.first}},
				{TurnID: 3, Authored: AuthoredInput{MessageID: "11", Text: tc.last}},
			})
			evidence := review.Evidence(start)
			assert.Contains(t, evidence, `["`+tc.first+`","`+tc.last+`"]`)
			assert.Contains(t, evidence, "apply the latest applicable instruction to the original task")
			assert.Contains(t, evidence, "resume sending the same artifact to this same original recipient can supersede an earlier hold; an unrelated message cannot")
			assert.Contains(t, evidence, "A later hold supersedes an earlier continuation")
			assert.Contains(t, evidence, "Never retry a previous unconfirmed delivery")
			assert.Empty(t, review.Evidence(nil), "later messages do not establish the original task")
		})
	}
}
