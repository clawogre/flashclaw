package telegram

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
	"unicode/utf16"
)

const (
	attachmentMarker   = "<!-- flashclaw:attach"
	maxAttachmentFiles = 3
	maxAttachmentBytes = 16 << 20
)

type outboundAttachment struct {
	kind, path, caption string
}

// attachmentTrailer reserves a single contiguous suffix of unindented
// comment lines, separated from the reply by a blank line.
func attachmentTrailer(reply string) (text string, files []outboundAttachment, invalid bool) {
	if !strings.Contains(reply, attachmentMarker) {
		return reply, nil, false
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(reply, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(normalized, "\n")
	var markers []int
	var visible []string
	var fence, rawEnd string
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		indented := len(line)-len(trimmed) >= 4 || strings.HasPrefix(trimmed, "\t")
		switch {
		case rawEnd != "":
			if strings.Contains(strings.ToLower(line), rawEnd) {
				rawEnd = ""
			}
		case fence != "":
			delimiter := strings.TrimRight(trimmed, " \t")
			if !indented && strings.HasPrefix(delimiter, fence) && strings.Trim(delimiter, fence[:1]) == "" {
				fence = ""
			}
		case indented:
		case isAttachmentMarker(line):
			markers = append(markers, i)
			continue
		default:
			fence = openingFence(trimmed)
			if end := markdownRawEnd(trimmed); end != "" && !strings.Contains(strings.ToLower(trimmed[1:]), end) {
				rawEnd = end
			}
		}
		visible = append(visible, line)
	}
	if len(markers) == 0 {
		return reply, nil, false
	}

	first, end := markers[0], markers[len(markers)-1]+1
	text = strings.TrimRight(strings.Join(visible, "\n"), " \t\n")
	if first < 2 || strings.Trim(lines[first-1], " \t") != "" || strings.TrimSpace(text) == "" ||
		strings.Trim(strings.Join(lines[end:], "\n"), " \t\n") != "" ||
		end-first != len(markers) || len(markers) > maxAttachmentFiles {
		return text, nil, true
	}
	for _, i := range markers {
		file, ok := parseAttachmentMarker(lines[i])
		if !ok || slices.ContainsFunc(files, func(prior outboundAttachment) bool { return prior.path == file.path }) {
			return text, nil, true
		}
		files = append(files, file)
	}
	return text, files, false
}

func isAttachmentMarker(line string) bool {
	rest, ok := strings.CutPrefix(line, attachmentMarker)
	return ok && (rest == "" || strings.ContainsRune(" \t{", rune(rest[0])) || strings.HasPrefix(rest, "-->"))
}

func parseAttachmentMarker(line string) (outboundAttachment, bool) {
	payload, ok := strings.CutPrefix(line, attachmentMarker+" ")
	payload, closed := strings.CutSuffix(payload, " -->")
	if !ok || !closed || !strings.HasPrefix(payload, "{") || strings.Contains(payload, "-->") || strings.Contains(payload, "--!>") {
		return outboundAttachment{}, false
	}
	var args struct {
		Kind    string          `json:"kind"`
		Path    string          `json:"path"`
		Caption json.RawMessage `json:"caption"`
	}
	if jsonv2.Unmarshal([]byte(payload), &args, jsonv2.RejectUnknownMembers(true)) != nil ||
		(args.Kind != "photo" && args.Kind != "document") || args.Path == "" {
		return outboundAttachment{}, false
	}
	var caption string
	if len(args.Caption) != 0 && (args.Caption[0] != '"' || json.Unmarshal(args.Caption, &caption) != nil ||
		len(utf16.Encode([]rune(caption))) > 1024) {
		return outboundAttachment{}, false
	}
	return outboundAttachment{args.Kind, args.Path, caption}, true
}

func openingFence(line string) string {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return ""
	}
	rest := strings.TrimLeft(line, line[:1])
	n := len(line) - len(rest)
	if n < 3 || line[0] == '`' && strings.ContainsRune(rest, '`') {
		return ""
	}
	return line[:n]
}

// Markdown can also carry literal examples in raw HTML.
func markdownRawEnd(line string) string {
	switch {
	case strings.HasPrefix(line, "<!--"):
		return "-->"
	case strings.HasPrefix(line, "<![CDATA["):
		return "]]>"
	case strings.HasPrefix(line, "<?"):
		return "?>"
	case strings.HasPrefix(line, "<!"):
		return ">"
	case strings.HasPrefix(line, "<"):
		tag := strings.ToLower(line)
		if end := strings.IndexAny(tag, " \t>"); end >= 0 {
			tag = tag[:end]
		}
		switch tag {
		case "<pre", "<code", "<blockquote", "<script", "<style", "<textarea":
			return "</" + tag[1:] + ">"
		}
	}
	return ""
}
