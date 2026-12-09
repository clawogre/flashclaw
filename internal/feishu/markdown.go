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
	postBlockEnd   = regexp.MustCompile(`^ {0,3}(#{1,6}([ \t]|$)|((-[ \t]*){3,}|(\*[ \t]*){3,}|(_[ \t]*){3,})$)`)
	postSetext     = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
	postListMarker = regexp.MustCompile(`^([-+*]|[0-9]{1,9}[.)])([ \t]+|$)`)
)

func richText(text string) string {
	return textPost("md", literalPostMarkdown(text))
}

func plainPost(text string) string {
	return textPost("text", text)
}

type outboundPostNode struct {
	Tag  string `json:"tag"`
	Text string `json:"text"`
}

func textPost(tag, text string) string {
	return encodePost([][]outboundPostNode{{{Tag: tag, Text: text}}})
}

func encodePost(paragraphs [][]outboundPostNode) string {
	post := map[string]struct {
		Content [][]outboundPostNode `json:"content"`
	}{"zh_cn": {Content: paragraphs}}
	content, _ := json.Marshal(post)
	return string(content)
}

// Scan an entity-decoded view for delimiters, but edit only the matched
// punctuation in the original text. Feishu mention and image guards also
// apply in code because the service's extension parsing order is unspecified.
func literalPostMarkdown(text string) string {
	return literalFeishuMarkdown(text, nil)
}

func literalFeishuMarkdown(text string, cardTags *regexp.Regexp) string {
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
	// In the richer card renderer, do not let raw extension tags add people,
	// links, or other embedded content. Ordinary Markdown is still enabled.
	if cardTags != nil {
		for _, match := range cardTags.FindAllStringIndex(view, -1) {
			escapes = append(escapes, match[0])
		}
	}
	for _, match := range postImage.FindAllStringIndex(view, -1) {
		escapes = append(escapes, match[0], match[1]-1)
	}
	code := postCodeRanges(text)
	inCode := func(index int) bool {
		if offsets != nil {
			index = offsets[index]
		}
		i := sort.Search(len(code), func(i int) bool { return code[i].end > index })
		return i < len(code) && code[i].start <= index
	}
	firstLabel := strings.IndexByte(view, '[')
	for _, match := range postInlineLink.FindAllStringIndex(view, -1) {
		if firstLabel >= 0 && firstLabel < match[0] && !inCode(match[1]-1) && !postWebDestination(view[match[1]:]) {
			escapes = append(escapes, match[1]-1)
		}
	}
	for _, match := range postReference.FindAllStringIndex(view, -1) {
		if !inCode(match[1]-1) && !postWebDestination(view[match[1]:]) {
			escapes = append(escapes, match[1]-1)
		}
	}
	for _, match := range postAngleLink.FindAllStringIndex(view, -1) {
		if !inCode(match[0]) && !postWebDestination(view[match[0]+1:]) {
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

type postCodeRange struct {
	start, end int
}

// Recognize fences, indented code (including within lists and block quotes),
// and matching inline backtick runs. Use raw bytes because entities cannot
// open code.
func postCodeRanges(text string) []postCodeRange {
	type container struct {
		contentColumn int // List indentation relative to the enclosing quote, if any.
		marker        byte
	}
	var ranges []postCodeRange
	var fenceStart, fenceWidth int
	var fenceMarker byte
	var indented postCodeRange
	var codeColumn int
	var containers []container
	paragraph := 0
	for start := 0; start < len(text); {
		lineEnd := start
		for lineEnd < len(text) && text[lineEnd] != '\r' && text[lineEnd] != '\n' {
			lineEnd++
		}
		next := lineEnd
		if next < len(text) {
			next++
			if text[lineEnd] == '\r' && next < len(text) && text[next] == '\n' {
				next++
			}
		}
		line := text[start:lineEnd]
		depth, lineColumn, contentColumn := 0, 0, 0
		for _, parent := range containers {
			if parent.marker == '>' {
				content, column, ok := postQuote(line, lineColumn, contentColumn)
				if !ok {
					break
				}
				line, lineColumn, contentColumn = content, column, column
			} else {
				column := lineColumn + parent.contentColumn
				if postIndent(line, lineColumn) < column && strings.Trim(line, " \t") != "" {
					break
				}
				contentColumn = column
			}
			depth++
		}
		trimmed := strings.TrimLeft(line, " \t")
		blank := trimmed == ""
		indent := postIndent(line, lineColumn)
		if fenceWidth != 0 {
			if depth == len(containers) {
				if !blank && indent-contentColumn <= 3 {
					marker, width, rest := postFence(trimmed)
					if marker == fenceMarker && width >= fenceWidth && strings.Trim(rest, " \t") == "" {
						ranges = append(ranges, postCodeRange{fenceStart, next})
						fenceWidth = 0
						paragraph = next
					}
				}
				start = next
				continue
			}
			// A missing container prefix ends the fence before this line.
			ranges = append(ranges, postCodeRange{fenceStart, start})
			fenceWidth = 0
			paragraph = start
		}
		if indented.end != 0 {
			// A blank line belongs to the range only if more code follows it.
			if depth == len(containers) && (blank || indent >= codeColumn) {
				if !blank {
					indented.end = next
				}
				start = next
				continue
			}
			ranges = append(ranges, indented)
			indented = postCodeRange{}
			paragraph = start
		}
	parseBlock:
		for {
			for {
				content, column, ok := postQuote(line, lineColumn, contentColumn)
				if !ok {
					break
				}
				ranges = appendPostInlineCode(ranges, text[paragraph:start], paragraph)
				paragraph = start
				containers = append(containers[:depth], container{marker: '>'})
				depth++
				line, lineColumn, contentColumn = content, column, column
			}
			trimmed = strings.TrimLeft(line, " \t")
			blank = trimmed == ""
			indent = postIndent(line, lineColumn)

			marker, width, rest := postFence(trimmed)
			opensFence := indent-contentColumn <= 3 && width != 0 && (marker == '~' || !strings.ContainsRune(rest, '`'))
			blockEnd := postBlockEnd.MatchString(line)
			// A paragraph can continue lazily across a dedent. Keep its
			// containers until a new block starts.
			if !blank && (paragraph == start || blockEnd || opensFence) {
				containers = containers[:depth]
			}
			if opensFence {
				ranges = appendPostInlineCode(ranges, text[paragraph:start], paragraph)
				fenceStart, fenceMarker, fenceWidth = start, marker, width
			} else if blank {
				containers = containers[:depth]
				ranges = appendPostInlineCode(ranges, text[paragraph:start], paragraph)
				paragraph = next
			} else if indent >= contentColumn+4 && paragraph == start {
				indented = postCodeRange{start, next}
				codeColumn = contentColumn + 4
			} else if (len(containers) == 0 || containers[len(containers)-1].marker == '>') &&
				(blockEnd || (paragraph < start && postSetext.MatchString(line))) {
				ranges = appendPostInlineCode(ranges, text[paragraph:start], paragraph)
				ranges = appendPostInlineCode(ranges, text[start:lineEnd], start)
				paragraph = next
			} else if marker := postListMarker.FindStringSubmatchIndex(trimmed); marker != nil && indent < contentColumn+4 && !postBlockEnd.MatchString(trimmed) {
				listMarker := trimmed[marker[2]:marker[3]]
				markerKind := listMarker[len(listMarker)-1]
				sibling := depth < len(containers) && containers[depth].marker == markerKind
				// Only a nonempty item starting at 1 can interrupt a
				// paragraph as a new ordered list.
				if paragraph == start || sibling || (marker[1] < len(trimmed) &&
					(len(listMarker) == 1 || listMarker[0] == '1' && len(listMarker) == 2)) {
					ranges = appendPostInlineCode(ranges, text[paragraph:start], paragraph)
					paragraph = start
					containers = containers[:depth]
					itemStart := indent
					// Each prefix starts a fresh item. Measure padding from its
					// actual column so tabs align with the rest of the line.
					for marker != nil {
						markerEnd := itemStart + marker[3]
						itemColumn := postIndent(trimmed[marker[3]:], markerEnd)
						empty := marker[1] == len(trimmed)
						validPadding := itemColumn-markerEnd <= 4
						if empty || !validPadding {
							itemColumn = markerEnd + 1
						}
						containers = append(containers, container{itemColumn - lineColumn, trimmed[marker[3]-1]})
						if empty {
							paragraph = next
						}
						if empty || !validPadding {
							break
						}
						trimmed = trimmed[marker[1]:]
						if content, column, ok := postQuote(trimmed, itemColumn, itemColumn); ok {
							containers = append(containers, container{marker: '>'})
							depth = len(containers)
							line, lineColumn, contentColumn = content, column, column
							continue parseBlock
						}
						fence, width, info := postFence(trimmed)
						if width != 0 && (fence == '~' || !strings.ContainsRune(info, '`')) {
							fenceStart, fenceMarker, fenceWidth = start, fence, width
							break
						}
						if postBlockEnd.MatchString(trimmed) {
							break
						}
						itemStart = itemColumn
						marker = postListMarker.FindStringSubmatchIndex(trimmed)
					}
				}
			}
			break
		}
		start = next
	}
	if fenceWidth != 0 {
		return append(ranges, postCodeRange{fenceStart, len(text)})
	}
	if indented.end != 0 {
		return append(ranges, indented)
	}
	return appendPostInlineCode(ranges, text[paragraph:], paragraph)
}

// postQuote removes one quote prefix from the scanning view of a line.
// A tab after the marker contributes one column to the prefix.
func postQuote(line string, lineColumn, contentColumn int) (string, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, ">") {
		return line, lineColumn, false
	}
	column := postIndent(line, lineColumn)
	if column < contentColumn || column-contentColumn > 3 {
		return line, lineColumn, false
	}
	content := trimmed[1:]
	column++
	if len(content) > 0 {
		switch content[0] {
		case ' ':
			content = content[1:]
			column++
		case '\t':
			padding := 4 - column%4
			content = strings.Repeat(" ", padding-1) + content[1:]
			column++
		}
	}
	return content, column, true
}

func postIndent(line string, column int) int {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return column
		}
	}
	return column
}

func postFence(trimmed string) (marker byte, width int, rest string) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, ""
	}
	marker = trimmed[0]
	for width < len(trimmed) && trimmed[width] == marker {
		width++
	}
	if width < 3 {
		return 0, 0, ""
	}
	return marker, width, trimmed[width:]
}

func appendPostInlineCode(ranges []postCodeRange, text string, offset int) []postCodeRange {
	type tickRun struct {
		start, end, closer int
	}
	var runs []tickRun
	for start := 0; start < len(text); {
		i := strings.IndexByte(text[start:], '`')
		if i < 0 {
			break
		}
		start += i
		end := start + 1
		for end < len(text) && text[end] == '`' {
			end++
		}
		runs = append(runs, tickRun{start: start, end: end})
		start = end
	}
	if len(runs) < 2 {
		return ranges
	}
	// Index the next run of each exact width. An odd backslash escape
	// consumes the first opening tick, but backslashes inside code are literal.
	next := make(map[int]int)
	for i := len(runs) - 1; i >= 0; i-- {
		run := &runs[i]
		escape := run.start
		for escape > 0 && text[escape-1] == '\\' {
			escape--
		}
		width := run.end - run.start
		run.closer = next[width-(run.start-escape)%2]
		next[width] = i
	}
	for i := 0; i < len(runs); i++ {
		if closer := runs[i].closer; closer != 0 {
			ranges = append(ranges, postCodeRange{offset + runs[i].start, offset + runs[closer].end})
			i = closer
		}
	}
	return ranges
}
