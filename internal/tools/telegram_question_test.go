package tools

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTelegramQuestionArguments(t *testing.T) {
	withOptions := func(options ...string) string {
		data, err := json.Marshal(TelegramQuestion{Text: "Question?", Options: options, Mode: QuestionSingle})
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
		{"blank label", withOptions("A", " \t"), "1 to 64 characters"},
		{"oversized label", withOptions("A", strings.Repeat("雪", 65)), "1 to 64 characters"},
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
		if err != nil || got.Text != "Question?" || got.Mode != QuestionMulti || !slices.Equal(got.Options, []string{"A", "B"}) {
			t.Fatalf("parsed %+v, %v", got, err)
		}
	})
}
