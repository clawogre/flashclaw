package tools

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var telegramQuestion = Definition{
	Name:        "ask_question",
	Description: "Ask one question as the final reply in this Telegram turn. Use single for one choice or multi for several choices. The user can also reply directly in text. Call this tool on its own and wait for the user's answer before continuing.",
	Parameters: json.RawMessage(`{
		"type":"object","additionalProperties":false,"required":["question","options","mode"],
		"properties":{
			"question":{"type":"string","minLength":1,"maxLength":1000},
			"options":{"type":"array","minItems":2,"maxItems":8,"uniqueItems":true,"items":{"type":"string","minLength":1,"maxLength":64}},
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
	Text    string       `json:"question"`
	Options []string     `json:"options"`
	Mode    QuestionMode `json:"mode"`
}

// WithTelegramQuestion stages a validated question and returns its display text
// as the terminal reply. The transport sends it after Session saves the text.
func WithTelegramQuestion(ctx context.Context, stage func(TelegramQuestion) string) context.Context {
	return withTurnTool(ctx, turnTool{def: telegramQuestion, terminal: true, execute: func(ctx context.Context, args string) TurnResult {
		q, err := parseQuestion(args)
		if err != nil {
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
	for i, option := range q.Options {
		option = strings.TrimSpace(option)
		if option == "" || utf8.RuneCountInString(option) > 64 || strings.ContainsFunc(option, func(r rune) bool {
			return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
		}) {
			return q, errors.New("each option must contain 1 to 64 characters on one line")
		}
		if slices.Contains(q.Options[:i], option) {
			return q, errors.New("option labels must be distinct")
		}
		q.Options[i] = option
	}
	return q, nil
}
