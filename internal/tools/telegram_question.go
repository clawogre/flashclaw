package tools

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"

	"flashclaw/internal/conversation"
)

var telegramQuestion = Definition{
	Name:        "ask_question",
	Description: "Ask one question as the final reply in this Telegram turn. Use single for one choice or multi for several choices. The user can also reply directly in text. Call this tool on its own and wait for the user's answer before continuing.",
	Parameters: json.RawMessage(`{
		"type":"object","additionalProperties":false,"required":["question","options","mode"],
		"properties":{
			"question":{"type":"string","minLength":1,"maxLength":1000},
			"options":{
				"type":"array","minItems":2,"maxItems":8,
				"description":"Distinct single-line options in display order.",
				"items":{
					"type":"object","additionalProperties":false,"required":["text"],
					"properties":{
						"text":{"type":"string","minLength":1,"description":"Option text, 1 to 15 Unicode grapheme clusters on one line."},
						"recommended":{"type":"boolean","description":"Mark this option as recommended. Defaults to false."}
					}
				}
			},
			"mode":{"type":"string","enum":["single","multi"]}
		}
	}`),
}

type QuestionMode string

const (
	QuestionSingle QuestionMode = "single"
	QuestionMulti  QuestionMode = "multi"
)

type TelegramQuestion struct {
	Text    string           `json:"question"`
	Options []QuestionOption `json:"options"`
	Mode    QuestionMode     `json:"mode"`
}

type QuestionOption struct {
	Text        string `json:"text"`
	Recommended bool   `json:"recommended,omitempty"`
}

// Label renders the option as displayed on a button or in a closed question.
func (o QuestionOption) Label() string {
	if o.Recommended {
		return o.Text + " (推荐)"
	}
	return o.Text
}

// ClosedOptionPrefix returns the display prefix for an option in a closed question.
func ClosedOptionPrefix(index int, selected uint8) string {
	if selected&(1<<index) != 0 {
		return "✅ "
	}
	return [...]string{"1️⃣ ", "2️⃣ ", "3️⃣ ", "4️⃣ ", "5️⃣ ", "6️⃣ ", "7️⃣ ", "8️⃣ "}[index]
}

// ClosedText renders the native-entity fallback and defines the result text budget.
func (q TelegramQuestion) ClosedText(selected uint8) string {
	var text strings.Builder
	text.WriteString(q.Text)
	for i, option := range q.Options {
		text.WriteByte('\n')
		text.WriteString(ClosedOptionPrefix(i, selected))
		text.WriteString(option.Label())
	}
	return text.String()
}

// HistoryText renders the question and its ordered options for the model.
func (q TelegramQuestion) HistoryText() string {
	var text strings.Builder
	text.WriteString(q.Text)
	text.WriteByte('\n')
	for i, option := range q.Options {
		fmt.Fprintf(&text, "\n%d. %s", i+1, option.Text)
	}
	return text.String()
}

// QuestionChoice validates a one-based button action and returns its selection bit.
func QuestionChoice(action string, count int) uint8 {
	if len(action) != 1 || action[0] < '1' || int(action[0]-'1') >= count {
		return 0
	}
	return 1 << (action[0] - '1')
}

// QuestionSelection describes the selected option numbers in a new user turn.
func QuestionSelection(channel string, mask uint8, count int) string {
	var picks []string
	for i := range count {
		if mask&(1<<i) != 0 {
			picks = append(picks, strconv.Itoa(i+1))
		}
	}
	return "通过 " + channel + " 按钮选择了第 " + strings.Join(picks, "、") + " 项。"
}

func (o *QuestionOption) UnmarshalJSON(data []byte) error {
	// Accept legacy string options alongside the object format advertised to providers.
	if len(data) > 0 && data[0] == '"' {
		var text string
		if err := jsonv2.Unmarshal(data, &text); err != nil {
			return err
		}
		*o = QuestionOption{Text: text}
		return nil
	}
	var fields struct {
		Text        string         `json:"text"`
		Recommended jsontext.Value `json:"recommended"`
	}
	if err := jsonv2.Unmarshal(data, &fields, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	switch string(fields.Recommended) {
	case "", "true", "false":
		*o = QuestionOption{Text: fields.Text, Recommended: string(fields.Recommended) == "true"}
		return nil
	default:
		return errors.New("recommended must be a boolean")
	}
}

// WithTelegramQuestion stages a validated question and returns its display text
// as the terminal reply. The transport sends it after Session saves the text.
func WithTelegramQuestion(ctx context.Context, stage func(TelegramQuestion) string) context.Context {
	return withTurnTool(ctx, turnTool{def: telegramQuestion, terminal: true, execute: func(ctx context.Context, args string) TurnResult {
		q, err := parseQuestion(args)
		if err != nil {
			reportInvalidArguments(ctx)
			return TurnResult{Output: resultJSON(nil, err)}
		}
		if ctx.Err() != nil {
			return TurnResult{Output: resultJSON(nil, errors.New("tool call canceled"))}
		}
		return TurnResult{Output: `{"status":"staged"}`, Terminal: &TerminalReply{Text: stage(q)}}
	}})
}

func parseQuestion(args string) (TelegramQuestion, error) {
	var q TelegramQuestion
	if len(args) > 24<<10 || jsonv2.Unmarshal([]byte(args), &q, jsonv2.RejectUnknownMembers(true)) != nil {
		return q, errors.New("invalid ask_question arguments; use one JSON object matching the tool schema")
	}
	q.Text = strings.TrimSpace(q.Text)
	if q.Text == "" || utf8.RuneCountInString(q.Text) > 1000 || strings.ContainsFunc(q.Text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) {
		return q, errors.New("question must contain 1 to 1000 characters of text")
	}
	if q.Mode != QuestionSingle && q.Mode != QuestionMulti {
		return q, errors.New("mode must be single or multi")
	}
	if len(q.Options) < 2 || len(q.Options) > 8 {
		return q, errors.New("provide 2 to 8 options")
	}
	seen := make(map[string]bool, len(q.Options))
	for i := range q.Options {
		option := &q.Options[i]
		if strings.ContainsFunc(option.Text, func(r rune) bool {
			return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
		}) {
			return q, errors.New("each option must contain 1 to 15 grapheme clusters on one line")
		}
		option.Text = strings.TrimSpace(option.Text)
		count := 0
		clusters := graphemes.FromString(option.Text)
		for clusters.Next() {
			count++
			if count > 15 {
				break
			}
		}
		if count == 0 || count > 15 {
			return q, errors.New("each option must contain 1 to 15 grapheme clusters on one line")
		}
		if seen[option.Text] {
			return q, errors.New("option labels must be distinct")
		}
		seen[option.Text] = true
	}
	// Number emojis take more UTF-16 units than check marks.
	units := 0
	for _, r := range q.ClosedText(0) {
		units += utf16.RuneLen(r)
	}
	if units > conversation.MaxTextUnits {
		return q, errors.New("closed question exceeds Telegram's message length limit; shorten the question or options")
	}
	return q, nil
}

// WithFeishuQuestion ends the turn only after Feishu confirms the card.
func WithFeishuQuestion(ctx context.Context, send func(context.Context, TelegramQuestion) error) context.Context {
	def := telegramQuestion
	def.Description = "Send a question and its option buttons as the final reply in this turn. Use single for one choice or multi for several choices. Call this tool once on its own, with both the full question and its options. A submitted choice starts a new turn."
	return withTurnTool(ctx, turnTool{def: def, terminal: true, execute: func(ctx context.Context, args string) TurnResult {
		q, err := parseQuestion(args)
		if err != nil {
			reportInvalidArguments(ctx)
			return TurnResult{Output: resultJSON(nil, err)}
		}
		if err := ctx.Err(); err != nil {
			return TurnResult{Err: err, Output: resultJSON(nil, err)}
		}
		if err := send(ctx, q); err != nil {
			return TurnResult{Err: err, Output: resultJSON(nil, err)}
		}
		return TurnResult{Output: `{"status":"sent"}`, Terminal: &TerminalReply{Text: q.HistoryText()}}
	}})
}
