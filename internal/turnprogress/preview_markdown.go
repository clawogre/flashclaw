package turnprogress

import (
	"slices"
	"strings"
	"unicode"
)

// closePreviewInline only repairs bold and inline code in the truncated
// prefix. It does not parse links or change the original characters.
func closePreviewInline(line string) string {
	body := strings.TrimRightFunc(line, unicode.IsSpace)
	text := []rune(body)
	var bold []rune
	var tail strings.Builder
	partialBold := false
	for i := 0; i < len(text); {
		mark := text[i]
		if mark == '\\' && i+1 < len(text) && strings.ContainsRune("\\`*_", text[i+1]) {
			i += 2
			continue
		}
		if mark != '`' && mark != '*' && mark != '_' {
			i++
			continue
		}
		end := previewRunEnd(text, i)
		width := end - i
		if mark == '`' {
			if end == len(text) {
				break // No code content after the opener.
			}
			if next := previewCodeEnd(text, end, width); next != 0 {
				i = next
				continue
			}
			if text[len(text)-1] == '`' {
				tail.WriteByte(' ') // Keep a different trailing run separate.
			}
			tail.WriteString(strings.Repeat("`", width))
			break
		}

		canClose := i > 0 && !unicode.IsSpace(text[i-1])
		canOpen := end < len(text) && !unicode.IsSpace(text[end])
		// Double underscores inside a word are not bold delimiters.
		if mark == '_' && canOpen && canClose && previewWord(text[i-1]) && previewWord(text[end]) {
			i = end
			continue
		}
		matches := len(bold) != 0 && bold[len(bold)-1] == mark
		switch {
		case matches && canClose && width == 2:
			bold = bold[:len(bold)-1]
		case matches && canClose && width == 1 && end == len(text) && body == line:
			partialBold = true // The cut retained half of the closer.
		case width == 2 && canOpen:
			bold = append(bold, mark)
		}
		i = end
	}
	if tail.Len() == 0 && len(bold) != 0 && (len(body)-len(strings.TrimRight(body, `\`)))%2 != 0 {
		tail.WriteByte('\\') // Do not let a dangling escape consume the closer.
	}
	for _, mark := range slices.Backward(bold) {
		tail.WriteRune(mark)
		if !partialBold {
			tail.WriteRune(mark)
		}
		partialBold = false
	}
	return body + tail.String() + line[len(body):]
}

func previewWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) }

func previewRunEnd(text []rune, start int) int {
	end := start + 1
	for end < len(text) && text[end] == text[start] {
		end++
	}
	return end
}

func previewCodeEnd(text []rune, start, width int) int {
	for i := start; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		end := previewRunEnd(text, i)
		if end-i == width {
			return end
		}
		i = end
	}
	return 0
}
