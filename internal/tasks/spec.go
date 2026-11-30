package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const (
	maxSteps            = 6
	maxDescriptionRunes = 80
	maxStepNameRunes    = 40
	maxCommandBytes     = 4096
	maxResultURLBytes   = 1024
	resultURLMarker     = "FLASHCLAW_TASK_URL="
	startToolName       = "start_background_task"
)

type Spec struct {
	Description      string `json:"description"`
	Steps            []Step `json:"steps"`
	RequireResultURL bool   `json:"require_result_url"`
}

type Step struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

type Starter func(context.Context, Spec) (int64, error)

var startDefinition = tools.Definition{
	Name: startToolName,
	Description: "Register one managed background task for the current /task_start request. Call only for an explicit request to execute; " +
		"for a request to draft or review a plan, respond with the plan. The returned task_id means registered. " +
		"Each step runs synchronously in its own Bash login shell in the workspace. Keep child processes in the foreground and propagate failures to the shell exit code. " +
		"For PR workflows set require_result_url=true and have the final step print exactly one standalone FLASHCLAW_TASK_URL=https://… line to stdout, with an authorized artifact link and no credentials, query or fragment. " +
		"Keep the description, step names and reply free of commands, output and secrets.",
	Parameters: json.RawMessage(`{
		"type":"object","additionalProperties":false,"required":["description","steps"],
		"properties":{
			"description":{"type":"string","minLength":1,"maxLength":80,"description":"Short safe one-line task title."},
			"steps":{"type":"array","minItems":1,"maxItems":6,"items":{
				"type":"object","additionalProperties":false,"required":["name","command"],
				"properties":{"name":{"type":"string","minLength":1,"maxLength":40,"description":"Short safe stage name."},
					"command":{"type":"string","minLength":1,"maxLength":4096,"description":"Synchronous Bash command, at most 4096 bytes."}}}},
			"require_result_url":{"type":"boolean","description":"Require a clean explicit result marker in the final step. Set for PR workflows."}
		}
	}`),
}

func WithStarter(ctx context.Context, start Starter) context.Context {
	return tools.WithTurnFunction(ctx, startDefinition, func(ctx context.Context, spec Spec) (any, error) {
		id, err := start(ctx, spec)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"task_id": id}, nil
	})
}

func (s Spec) validate() (Spec, error) {
	if !safeLabel(s.Description, maxDescriptionRunes) {
		return Spec{}, errors.New("task description must be one nonblank line of at most 80 characters")
	}
	if len(s.Steps) == 0 || len(s.Steps) > maxSteps {
		return Spec{}, errors.New("provide one to six task steps")
	}
	s.Description = strings.Clone(strings.TrimSpace(s.Description))
	s.Steps = slices.Clone(s.Steps)
	for i, step := range s.Steps {
		if !safeLabel(step.Name, maxStepNameRunes) {
			return Spec{}, errors.New("step names must be one nonblank line of at most 40 characters")
		}
		if len(step.Command) > maxCommandBytes || strings.TrimSpace(step.Command) == "" ||
			!utf8.ValidString(step.Command) || strings.ContainsRune(step.Command, 0) {
			return Spec{}, errors.New("each step needs a nonblank UTF-8 command of at most 4096 bytes without NUL")
		}
		s.Steps[i].Name = strings.Clone(strings.TrimSpace(step.Name))
	}
	return s, nil
}

func invalidDisplayRune(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

func safeLabel(s string, maxRunes int) bool {
	label := strings.TrimSpace(s)
	return label != "" && utf8.ValidString(s) && utf8.RuneCountInString(label) <= maxRunes &&
		!strings.ContainsFunc(s, invalidDisplayRune)
}

func resultURL(stdout string, truncated bool) (string, Diagnostic) {
	if truncated {
		return "", ResultTruncated
	}
	var result string
	for line := range strings.SplitSeq(stdout, "\n") {
		raw, ok := strings.CutPrefix(line, resultURLMarker)
		if !ok {
			continue
		}
		if result != "" || !validResultURL(raw) {
			return "", ResultInvalid
		}
		result = raw
	}
	if result == "" {
		return "", ResultMissing
	}
	return result, ""
}

func validResultURL(raw string) bool {
	if len(raw) > maxResultURLBytes || !strings.HasPrefix(raw, "https://") || strings.ContainsAny(raw, "?#\\") ||
		strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return false
	}
	link, err := url.Parse(raw)
	if err != nil || link.User != nil || link.Hostname() == "" || link.String() != raw || strings.Contains(link.Host, "%") ||
		!utf8.ValidString(link.Path) || strings.ContainsFunc(link.Path, invalidDisplayRune) || strings.ContainsRune(link.Path, '\\') {
		return false
	}
	host := link.Hostname()
	if strings.HasPrefix(link.Host, "[") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return false
		}
	} else if !validResultHostname(host) {
		return false
	}
	if strings.HasSuffix(link.Host, ":") {
		return false
	}
	if port := link.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n != 0
	}
	return true
}

func validResultHostname(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") ||
			strings.ContainsFunc(label, func(r rune) bool {
				return r != '-' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
			}) {
			return false
		}
	}
	return host != ""
}
