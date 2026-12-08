package artifact

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
	"unicode/utf16"
)

const Marker = "<!-- flashclaw:attach"

type Directive struct {
	Kind, Path, Caption string
}

// Trailer reserves a single contiguous suffix of unindented
// comment lines, separated from the reply by a blank line.
func Trailer(reply string, maxFiles int) (text string, files []Directive, invalid bool) {
	if !strings.Contains(reply, Marker) {
		return reply, nil, false
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(reply, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(normalized, "\n")
	var markers []int
	var visible strings.Builder
	var fence, rawEnd string
	var fenceIndent, offset int
	var items []listItem
	var paragraph bool
	for i, line := range lines {
		start := offset
		offset += len(line)
		if i < len(lines)-1 {
			if strings.HasPrefix(reply[offset:], "\r\n") {
				offset++
			}
			offset++
		}
		trimmed, indent := markdownIndent(line, 0)
		if fence != "" && trimmed != "" && indent < fenceIndent {
			// A nonblank line outside the list ends its fenced block. Scan
			// the line again at top level, where it can open its own block.
			fence, fenceIndent = "", 0
		}
		switch {
		case rawEnd != "":
			if strings.Contains(strings.ToLower(line), rawEnd) {
				rawEnd = ""
			}
		case fence != "":
			delimiter := strings.TrimRight(trimmed, " \t")
			if indent-fenceIndent < 4 && strings.HasPrefix(delimiter, fence) && strings.Trim(delimiter, fence[:1]) == "" {
				fence, fenceIndent = "", 0
			}
		case isAttachmentMarker(line):
			markers = append(markers, i)
			paragraph = false
			continue
		default:
			if trimmed == "" {
				paragraph = false
			} else {
				items, fence, fenceIndent, paragraph = scanListLine(items, trimmed, indent, paragraph)
			}
			if indent < 4 {
				if end := markdownRawEnd(trimmed); end != "" {
					paragraph = false
					if !strings.Contains(strings.ToLower(trimmed[1:]), end) {
						rawEnd = end
					}
				}
			}
		}
		visible.WriteString(reply[start:offset])
	}
	if len(markers) == 0 {
		return reply, nil, false
	}

	first, end := markers[0], markers[len(markers)-1]+1
	text = strings.TrimRight(visible.String(), " \t\r\n")
	if first < 2 || strings.Trim(lines[first-1], " \t") != "" || strings.TrimSpace(text) == "" ||
		strings.Trim(strings.Join(lines[end:], "\n"), " \t\n") != "" ||
		end-first != len(markers) || maxFiles > 0 && len(markers) > maxFiles {
		return text, nil, true
	}
	for _, i := range markers {
		file, ok := parseAttachmentMarker(lines[i])
		if !ok || slices.ContainsFunc(files, func(prior Directive) bool { return prior.Path == file.Path }) {
			return text, nil, true
		}
		files = append(files, file)
	}
	return text, files, false
}

func markdownIndent(line string, column int) (string, int) {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return line[i:], column
		}
	}
	return "", column
}

type listItem struct {
	content     int
	delimiter   byte
	siblingOnly bool
}

func scanListLine(items []listItem, line string, column int, paragraph bool) ([]listItem, string, int, bool) {
	depth := len(items)
	for depth > 0 && (items[depth-1].siblingOnly || column < items[depth-1].content) {
		depth--
	}
	inside := items[:depth]
	base := 0
	if depth > 0 {
		base = inside[depth-1].content
	}
	var sibling byte
	if depth < len(items) && column < items[depth].content {
		sibling = items[depth].delimiter
	}
	for column-base < 4 {
		if line == "" || isThematicBreak(line) || isATXHeading(line) ||
			paragraph && sibling == 0 && strings.Trim(strings.TrimRight(line, " \t"), "=") == "" {
			return inside, "", 0, false
		}
		if line[0] == '>' {
			// A quote opens a block and can itself contain a lazy paragraph.
			return inside, "", 0, true
		}
		if fence := openingFence(line); fence != "" {
			return inside, fence, base, false
		}
		width := listMarkerWidth(line)
		if width == 0 {
			break
		}
		delimiter := line[width-1]
		markerEnd := column + width
		content, contentColumn := markdownIndent(line[width:], markerEnd)
		if contentColumn == markerEnd || contentColumn-markerEnd > 4 {
			if paragraph && (sibling == '.' || sibling == ')') && delimiter == '.' && len(content) > 0 &&
				contentColumn == markerEnd && content[0] >= '0' && content[0] <= '9' {
				// A version or decimal can continue the paragraph. Retain
				// the list delimiter for a sibling, but never its content indent.
				inside = items[:depth+1]
				inside[depth].siblingOnly = true
				return inside, "", 0, true
			}
			// A rejected marker cannot lend the next line the old item's indent.
			return inside, "", 0, true
		}
		// Only a sibling with the same delimiter can continue an ordered
		// list at a number other than one during a paragraph.
		if paragraph && delimiter != sibling &&
			(content == "" || width > 1 && strings.TrimLeft(line[:width-1], "0") != "1") {
			return inside, "", 0, true
		}
		inside = append(inside, listItem{content: contentColumn, delimiter: delimiter})
		line, column, base = content, contentColumn, contentColumn
		paragraph, sibling = false, 0
	}
	if paragraph && sibling != 0 {
		// A lazy dedent across multiple items can resume at the outer
		// sibling, but subsequent indentation cannot revive the deeper list.
		inside = items[:depth+1]
		inside[depth].siblingOnly = inside[depth].siblingOnly || len(items) > depth+1
	}
	return inside, "", 0, paragraph || column-base < 4
}

func isATXHeading(line string) bool {
	rest := strings.TrimLeft(line, "#")
	width := len(line) - len(rest)
	return width >= 1 && width <= 6 && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

func isThematicBreak(line string) bool {
	if line == "" || !strings.ContainsRune("-*_", rune(line[0])) {
		return false
	}
	marker, count := line[0], 0
	for i := range len(line) {
		switch line[i] {
		case marker:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

func listMarkerWidth(line string) int {
	if line == "" {
		return 0
	}
	if strings.ContainsRune("-+*", rune(line[0])) {
		return 1
	}
	n := 0
	for n < len(line) && n < 9 && line[n] >= '0' && line[n] <= '9' {
		n++
	}
	if n > 0 && n < len(line) && (line[n] == '.' || line[n] == ')') {
		return n + 1
	}
	return 0
}

func isAttachmentMarker(line string) bool {
	rest, ok := strings.CutPrefix(line, Marker)
	return ok && (rest == "" || strings.ContainsRune(" \t{", rune(rest[0])) || strings.HasPrefix(rest, "-->"))
}

func parseAttachmentMarker(line string) (Directive, bool) {
	payload, ok := strings.CutPrefix(line, Marker+" ")
	payload, closed := strings.CutSuffix(payload, " -->")
	if !ok || !closed || !strings.HasPrefix(payload, "{") || strings.Contains(payload, "-->") || strings.Contains(payload, "--!>") {
		return Directive{}, false
	}
	var args struct {
		Kind    string          `json:"kind"`
		Path    string          `json:"path"`
		Caption json.RawMessage `json:"caption"`
	}
	if jsonv2.Unmarshal([]byte(payload), &args, jsonv2.RejectUnknownMembers(true)) != nil ||
		(args.Kind != "photo" && args.Kind != "document") || args.Path == "" {
		return Directive{}, false
	}
	var caption string
	if len(args.Caption) != 0 && (args.Caption[0] != '"' || json.Unmarshal(args.Caption, &caption) != nil ||
		len(utf16.Encode([]rune(caption))) > 1024) {
		return Directive{}, false
	}
	return Directive{args.Kind, args.Path, caption}, true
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
