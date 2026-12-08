package feishu

import (
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

var (
	postMention    = regexp.MustCompile(`(?i)<\s*/?at(?:[\s/>]|$)`)
	postImage      = regexp.MustCompile(`!\\*\[`)
	postInlineLink = regexp.MustCompile(`\]\(`)
	postReference  = regexp.MustCompile(`\[(?:\\.|[^\[\]\\\r\n])+\]:`)
	postAngleLink  = regexp.MustCompile(`<[a-zA-Z][a-zA-Z0-9+.-]*:[^\s<>]*>`)
	postEntity     = regexp.MustCompile(`&(?:#[xX][0-9a-fA-F]+|#[0-9]+|[a-zA-Z][a-zA-Z0-9]*);?`)
	postWebScheme  = regexp.MustCompile(`(?i)^https?\\?:\\?/\\?/`)
)

func richText(text string) string {
	text = literalPostMarkdown(text)
	type node struct {
		Tag  string `json:"tag"`
		Text string `json:"text"`
	}
	post := map[string]struct {
		Content [][]node `json:"content"`
	}{"zh_cn": {Content: [][]node{{{Tag: "md", Text: text}}}}}
	content, _ := json.Marshal(post)
	return string(content)
}

// Scan an entity-decoded view for delimiters, but edit only the matched
// punctuation in the original text. Feishu's extension parsing order is
// unspecified, so these rewrites do not depend on recognizing code spans.
func literalPostMarkdown(text string) string {
	view := text
	var offsets []int
	if entities := postEntity.FindAllStringIndex(text, -1); len(entities) != 0 {
		var decoded strings.Builder
		offsets = make([]int, 0, len(text)+1)
		start := 0
		for _, entity := range entities {
			for i := start; i < entity[0]; i++ {
				offsets = append(offsets, i)
			}
			decoded.WriteString(text[start:entity[0]])
			raw := text[entity[0]:entity[1]]
			value := html.UnescapeString(raw)
			// Leave any unmatched suffix of a semicolonless entity mapped
			// to its original bytes.
			end := entity[1]
			for len(raw) > 0 && len(value) > 0 && raw[len(raw)-1] == value[len(value)-1] {
				raw = raw[:len(raw)-1]
				value = value[:len(value)-1]
				end--
			}
			for range len(value) {
				offsets = append(offsets, entity[0])
			}
			decoded.WriteString(value)
			for i := end; i < entity[1]; i++ {
				offsets = append(offsets, i)
			}
			decoded.WriteString(text[end:entity[1]])
			start = entity[1]
		}
		decoded.WriteString(text[start:])
		for i := start; i <= len(text); i++ {
			offsets = append(offsets, i)
		}
		view = decoded.String()
	}

	var escapes []int
	for _, match := range postMention.FindAllStringIndex(view, -1) {
		escapes = append(escapes, match[0])
	}
	for _, match := range postImage.FindAllStringIndex(view, -1) {
		escapes = append(escapes, match[0], match[1]-1)
	}
	firstLabel := strings.IndexByte(view, '[')
	for _, match := range postInlineLink.FindAllStringIndex(view, -1) {
		if firstLabel >= 0 && firstLabel < match[0] && !postWebDestination(view[match[1]:]) {
			escapes = append(escapes, match[1]-1)
		}
	}
	for _, match := range postReference.FindAllStringIndex(view, -1) {
		if !postWebDestination(view[match[1]:]) {
			escapes = append(escapes, match[1]-1)
		}
	}
	for _, match := range postAngleLink.FindAllStringIndex(view, -1) {
		if !postWebDestination(view[match[0]+1:]) {
			escapes = append(escapes, match[0])
		}
	}

	if len(escapes) == 0 {
		return text
	}
	sort.Ints(escapes)
	var result strings.Builder
	start := 0
	for _, index := range escapes {
		escapeStart := index
		for escapeStart > 0 && view[escapeStart-1] == '\\' {
			escapeStart--
		}
		from, to := escapeStart, index+1
		if offsets != nil {
			from, to = offsets[from], offsets[to]
		}
		if from < start {
			continue
		}
		result.WriteString(text[start:from])
		// Normalize an escape run that includes an entity-encoded backslash
		// so the serialized Markdown has an odd number of literal escapes.
		result.WriteString(view[escapeStart:index])
		if (index-escapeStart)%2 == 0 {
			result.WriteByte('\\')
		}
		result.WriteByte(view[index])
		start = to
	}
	result.WriteString(text[start:])
	return result.String()
}

func postWebDestination(text string) bool {
	text = strings.TrimLeft(text, " \t\r\n")
	text = strings.TrimPrefix(text, "<")
	scheme := postWebScheme.FindStringIndex(text)
	if scheme == nil {
		return false
	}
	authority := text[scheme[1]:]
	if end := strings.IndexAny(authority, "/?# \t\r\n>)"); end >= 0 {
		authority = authority[:end]
	}
	u, err := url.Parse("https://" + authority)
	return err == nil && u.Hostname() != ""
}
