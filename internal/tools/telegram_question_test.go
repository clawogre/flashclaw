package tools

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTelegramQuestionArguments(t *testing.T) {
	withOptions := func(options ...string) string {
		data, err := json.Marshal(struct {
			Question string       `json:"question"`
			Options  []string     `json:"options"`
			Mode     QuestionMode `json:"mode"`
		}{"Question?", options, QuestionSingle})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, tc := range []struct{ name, args, want string }{
		{"array", `[]`, "invalid ask_question arguments"},
		{"extra field", `{"question":"Question?","options":["A","B"],"mode":"single","chat_id":-100}`, "invalid ask_question arguments"},
		{"duplicate field", `{"question":"Question?","options":["A","B"],"mode":"single","mode":"multi"}`, "invalid ask_question arguments"},
		{"missing mode", `{"question":"Question?","options":["A","B"]}`, "mode must be"},
		{"blank question", `{"question":" ","options":["A","B"],"mode":"single"}`, "question must contain"},
		{"oversized question", fmt.Sprintf(`{"question":%q,"options":["A","B"],"mode":"single"}`, strings.Repeat("a", 1001)), "question must contain"},
		{"too few options", withOptions("A"), "2 to 8 options"},
		{"too many options", withOptions("A", "B", "C", "D", "E", "F", "G", "H", "I"), "2 to 8 options"},
		{"blank label", withOptions("A", " "), "1 to 15 grapheme clusters"},
		{"oversized label", withOptions("A", strings.Repeat("雪", 16)), "1 to 15 grapheme clusters"},
		{"oversized emoji label", withOptions("A", strings.Repeat("👍🏽", 16)), "1 to 15 grapheme clusters"},
		{"edge newline", withOptions("A", "two\n"), "one line"},
		{"Unicode line separator", withOptions("A", "one\u2028two"), "one line"},
		{"duplicate with different recommendation", `{"question":"Question?","options":["A",{"text":" A ","recommended":true}],"mode":"single"}`, "must be distinct"},
		{"nonboolean recommendation", `{"question":"Question?","options":["A",{"text":"B","recommended":"true"}],"mode":"single"}`, "invalid ask_question arguments"},
		{"null recommendation", `{"question":"Question?","options":["A",{"text":"B","recommended":null}],"mode":"single"}`, "invalid ask_question arguments"},
		{"unknown option field", `{"question":"Question?","options":["A",{"text":"B","selected":true}],"mode":"single"}`, "invalid ask_question arguments"},
		{"multiline label", withOptions("A", "one\ntwo"), "one line"},
		{"duplicate label", withOptions(" A ", "A"), "must be distinct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseQuestion(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
	t.Run("normalized text", func(t *testing.T) {
		got, err := parseQuestion(`{"question":" Question?\n","options":[" A ","B"],"mode":"multi"}`)
		if err != nil || got.Text != "Question?" || got.Mode != QuestionMulti || !slices.Equal(got.Options, []QuestionOption{{Text: "A"}, {Text: "B"}}) {
			t.Fatalf("parsed %+v, %v", got, err)
		}
	})
}

func TestTelegramQuestionGraphemeLimit(t *testing.T) {
	for _, cluster := range []string{"👍🏽", "e\u0301", "👨‍👩‍👧‍👦", "🇨🇳"} {
		t.Run(cluster, func(t *testing.T) {
			label := strings.Repeat(cluster, 15)
			args := fmt.Sprintf(`{"question":"Question?","options":[{"text":%q,"recommended":true},{"text":"B"},{"text":"C","recommended":false}],"mode":"multi"}`, label)
			got, err := parseQuestion(args)
			if err != nil {
				t.Fatal(err)
			}
			want := []QuestionOption{{Text: label, Recommended: true}, {Text: "B"}, {Text: "C"}}
			if !slices.Equal(got.Options, want) {
				t.Fatalf("parsed options %+v, want %+v", got.Options, want)
			}
		})
	}
}

func TestTelegramQuestionClosureBudget(t *testing.T) {
	const prompt = "Choose 👍🏽"
	const fixedText = prompt + "\n──────────\n1️⃣ e (推荐)\n2️⃣ B"
	marks := 4096 - len(utf16.Encode([]rune(fixedText)))

	for _, tc := range []struct {
		name      string
		marks     int
		wantError bool
	}{
		{name: "exactly fits", marks: marks},
		{name: "one unit over", marks: marks + 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			label := "e" + strings.Repeat("\u0301", tc.marks)
			args := fmt.Sprintf(`{"question":%q,"options":[{"text":%q,"recommended":true},"B"],"mode":"single"}`, prompt, label)
			var staged []TelegramQuestion
			ctx := WithTelegramQuestion(t.Context(), func(q TelegramQuestion) string {
				staged = append(staged, q)
				return q.Text
			})
			result := ForTurn(ctx, nil).Execute(ctx, "ask_question", args)
			if tc.wantError {
				assert.Nil(t, result.Terminal)
				assert.Empty(t, staged)
				assert.Contains(t, result.Output, "closed question exceeds Telegram's message length limit")
				return
			}
			require.NotNil(t, result.Terminal)
			require.Len(t, staged, 1)
			assert.Equal(t, label, staged[0].Options[0].Text)
			assert.Len(t, utf16.Encode([]rune(staged[0].ClosedText(0))), 4096)
		})
	}
}
