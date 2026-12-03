package conversation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
)

type fixedModelHistory struct {
	fakeHistory
	ref string
}

func (h *fixedModelHistory) TopicModel(context.Context, Key) (string, error) { return h.ref, nil }

func (h *fixedModelHistory) SetTopicModel(_ context.Context, _ Key, ref string) error {
	h.ref = ref
	return nil
}

type modelResolverFixture struct {
	modelFunc
	selected Model
}

func (r modelResolverFixture) ResolveTopicModel(string) (Model, error) { return r.selected, nil }

type countedSummaryFixture struct {
	summarizingModel
	count texttokens.Counter
}

func (m countedSummaryFixture) TextCounter() texttokens.Counter { return m.count }

func TestTopicModelControlsAutoCompactionEstimate(t *testing.T) {
	const question = "next"
	const previous = "previous"
	const answer = "answer"
	require.EqualValues(t, 200_000, contextTokenBudget)

	for _, tc := range []struct {
		name  string
		extra int64
	}{{"at budget", 0}, {"one over budget", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fixedModelHistory{ref: "other/model"}
			history.seed(Turn{User: previous, Assistant: answer})
			summaryCalls, chatCalls := 0, 0
			var progress []CompactionProgress
			historyTokens := int64(contextTokenBudget) - 3*messageFramingTokens - 2 + tc.extra
			selected := countedSummaryFixture{
				count: func(text string) (int64, bool) {
					if text == previous {
						return historyTokens, true
					}
					return 1, true
				},
				summarizingModel: summarizingModel{
					modelFunc: func(_ context.Context, messages []Message) (string, error) {
						chatCalls++
						if tc.extra == 0 {
							assert.Equal(t, previous, messages[0].Content)
						} else {
							assert.Equal(t, summaryHistoryHeading+"short summary", messages[0].Content)
						}
						return "reply", nil
					},
					summarize: func(_ context.Context, transcript string) (string, error) {
						summaryCalls++
						assert.Contains(t, transcript, previous)
						return "short summary", nil
					},
				},
			}
			defaultModel := modelResolverFixture{
				modelFunc: func(context.Context, []Message) (string, error) {
					t.Error("global chat model was called")
					return "", nil
				},
				selected: selected,
			}
			ctx := WithCompactionObserver(t.Context(), func(p CompactionProgress) { progress = append(progress, p) })
			_, err := New(defaultModel, history, Key{ChatID: 42}).Reply(ctx, question)
			require.NoError(t, err)
			assert.Equal(t, 1, chatCalls)
			assert.EqualValues(t, tc.extra, summaryCalls)
			if tc.extra == 0 {
				assert.Empty(t, progress)
			} else {
				require.Len(t, progress, 2)
				assert.Equal(t, historyTokens+2*messageFramingTokens+1, progress[0].Result.BeforeTokens)
				assert.EqualValues(t, 1+messageFramingTokens, progress[1].Result.AfterTokens)
			}
		})
	}
}
