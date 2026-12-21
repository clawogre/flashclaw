package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

const invalidYAML = "invalid YAML configuration"

// Only locally constructed messages may use this error. An UnmarshalYAML
// method can return it to preserve a safe field name and node position.
type yamlValueError struct {
	line   int
	column int
	what   string
}

func yamlValueAt(node yaml.Node, what string) *yamlValueError {
	return &yamlValueError{line: node.Line, column: node.Column, what: what}
}

func (e *yamlValueError) Error() string {
	if e.line <= 0 {
		return e.what
	}
	return fmt.Sprintf("line %d, column %d: %s", e.line, e.column, e.what)
}

var (
	yamlLine      = regexp.MustCompile(`\Aline ([0-9]+): `)
	yamlDuplicate = regexp.MustCompile(`\Amapping key .* already defined at line ([0-9]+)\z`)
	yamlUnknown   = regexp.MustCompile(`(?s)\Afield .* not found in type (config\.[A-Za-z]+)\z`)
	yamlType      = regexp.MustCompile(`(?s)\Acannot unmarshal !![a-z]+(?: .*?)? into (\S+)\z`)
)

func explainYAMLError(path string, err error) error {
	if valueErr, ok := errors.AsType[*yamlValueError](err); ok {
		return fmt.Errorf("%s in %q: %s", invalidYAML, path, valueErr)
	}
	if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
		var details []string
		const maxDetails = 8
		for i, detail := range typeErr.Errors {
			if i == maxDetails {
				details = append(details, fmt.Sprintf("%d more YAML errors", len(typeErr.Errors)-i))
				break
			}
			line, message := splitYAMLLine(detail)
			what := describeYAMLTypeError(message)
			if line != "" {
				what = "line " + line + ": " + what
			}
			details = append(details, what)
		}
		return fmt.Errorf("%s in %q: %s", invalidYAML, path, strings.Join(details, "; "))
	}

	line, detail := splitYAMLLine(strings.TrimPrefix(err.Error(), "yaml: "))
	// Do not attach the original error, even as a wrapped cause. Some parser
	// messages and type errors contain input text (including keys and tags).
	what := "YAML syntax or structure error"
	switch detail {
	case "did not find expected key", "did not find expected ':'", "mapping values are not allowed in this context":
		what = "invalid mapping (check indentation and colons)"
	case "did not find expected node content", "did not find expected ',' or ']'", "did not find expected ',' or '}'", "found unexpected end of stream":
		what = "incomplete or malformed YAML value (check quotes and brackets)"
	}
	// The syntax error's line can describe parser context, not the bad token.
	if line != "" {
		what = "near line " + line + ": " + what
	}
	return fmt.Errorf("%s in %q: %s", invalidYAML, path, what)
}

func splitYAMLLine(detail string) (line, message string) {
	if match := yamlLine.FindStringSubmatch(detail); match != nil {
		return match[1], detail[len(match[0]):]
	}
	return "", detail
}

// yaml.v3 provides unstructured details for strict decoding failures. Render
// only fixed text, numeric positions, and allowlisted schema/type labels.
func describeYAMLTypeError(detail string) string {
	if match := yamlDuplicate.FindStringSubmatch(detail); match != nil {
		return "duplicate YAML key (first defined at line " + match[1] + ")"
	}
	if match := yamlUnknown.FindStringSubmatch(detail); match != nil {
		switch match[1] {
		case "config.Config":
			return "unknown top-level field (check the field name and options supported by this FlashClaw version)"
		case "config.Provider":
			return "unknown field in a providers entry"
		case "config.Model":
			return "unknown field in model, summary_model or memory_model"
		case "config.OpenViking":
			return "unknown field in openviking"
		case "config.Telegram", "config.Feishu", "config.Storage", "config.Codex", "config.Tracing":
			return "unknown field in " + strings.ToLower(strings.TrimPrefix(match[1], "config."))
		}
		return "unknown configuration field"
	}
	if match := yamlType.FindStringSubmatch(detail); match != nil {
		expected := "a compatible YAML value"
		switch match[1] {
		case "int", "int64", "config.byteLimit":
			expected = "an integer within range"
		case "bool":
			expected = "a boolean"
		case "string":
			expected = "a string"
		case "[]string", "config.groupChatIDs":
			expected = "a list"
		case "config.Config", "config.Provider", "config.Model", "config.OpenViking", "config.Telegram", "config.Feishu", "config.Storage", "config.Codex", "config.Tracing", "map[string]config.Provider":
			expected = "a YAML mapping"
		}
		return "invalid value type or range (expected " + expected + ")"
	}
	return "cannot decode YAML value"
}
