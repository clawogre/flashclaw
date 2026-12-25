package turnprogress

import (
	"slices"
	"strings"
	"unicode"
)

type previewDelimiter struct {
	mark     rune
	width    int
	canClose bool
}

// closePreviewInline balances inline styles on a short, truncated line. The
// original characters stay in order. Do not manufacture link targets, HTML,
// or block-level Markdown from an incomplete preview.
func closePreviewInline(line string) string {
	body := strings.TrimRightFunc(line, unicode.IsSpace)
	text := []rune(body)
	var open []previewDelimiter
	var tail strings.Builder
	labelDepth := 0
	for i := 0; i < len(text); {
		mark := text[i]
		if previewEscapeAt(text, i) {
			i += 2
			continue
		}
		switch {
		case mark == '[':
			labelDepth++
		case mark == ']' && labelDepth > 0:
			labelDepth--
			if next := previewLinkEnd(text, i+1); next != 0 {
				i = next
				continue
			}
		}
		if mark != '`' && mark != '*' && mark != '_' && mark != '~' {
			i++
			continue
		}
		end := previewRunEnd(text, i)
		width := end - i
		if mark == '`' {
			if end == len(text) {
				break // An opener at the cut has no inline content to close.
			}
			if next := previewCodeEnd(text, end, width); next != 0 {
				i = next
				continue
			}
			if text[len(text)-1] == '`' {
				tail.WriteByte(' ') // Don't merge a different backtick run with the closer.
			}
			tail.WriteString(strings.Repeat("`", width))
			break
		}

		canOpen, canClose := previewFlanking(text, i, end)
		// A trailing half-closer can consume one tilde from an open ~~.
		// Never use a single tilde to open a style.
		if mark == '~' && width == 1 && end == len(text) && canClose {
			open, _ = consumePreviewClosers(open, mark, width, false)
		} else if mark != '~' || width == 2 {
			if canClose {
				open, width = consumePreviewClosers(open, mark, width, canOpen)
			}
			if canOpen && width != 0 && end < len(text) {
				open = append(open, previewDelimiter{mark, width, canClose})
			}
		}
		i = end
	}
	if tail.Len() == 0 && len(open) != 0 {
		// A dangling Markdown escape would otherwise escape the synthetic closer.
		if (len(body)-len(strings.TrimRight(body, `\`)))%2 != 0 {
			tail.WriteByte('\\')
		}
	}
	for _, o := range slices.Backward(open) {
		tail.WriteString(strings.Repeat(string(o.mark), o.width))
	}
	return body + tail.String() + line[len(body):]
}

// Skip a complete inline link destination, not its label or surrounding
// text. Bare URLs may contain balanced or backslash-escaped parentheses.
// Once a URL starts, punctuation in it is not a Markdown style delimiter.
func previewLinkEnd(text []rune, start int) int {
	if start == len(text) || text[start] != '(' {
		return 0
	}
	depth := 1
	for i := start + 1; i < len(text); i++ {
		if previewEscapeAt(text, i) {
			i++
			continue
		}
		if unicode.IsSpace(text[i]) || text[i] == '<' || text[i] == '>' {
			return 0
		}
		switch text[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

func previewEscapeAt(text []rune, i int) bool {
	return text[i] == '\\' && i+1 < len(text) && text[i+1] < 128 && previewPunctuation(text[i+1])
}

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

func previewPunctuation(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

func previewFlanking(text []rune, start, end int) (canOpen, canClose bool) {
	before, after := ' ', '…' // The ellipsis follows the last character of the preview.
	if start != 0 {
		before = text[start-1]
	}
	if end < len(text) {
		after = text[end]
	}
	beforeSpace, afterSpace := unicode.IsSpace(before), unicode.IsSpace(after)
	beforePunct, afterPunct := previewPunctuation(before), previewPunctuation(after)
	left := !afterSpace && (!afterPunct || beforeSpace || beforePunct)
	right := !beforeSpace && (!beforePunct || afterSpace || afterPunct)
	if text[start] == '_' {
		return left && (!right || beforePunct), right && (!left || afterPunct)
	}
	return left, right
}

func consumePreviewClosers(open []previewDelimiter, mark rune, width int, canOpen bool) ([]previewDelimiter, int) {
	for i := len(open) - 1; i >= 0 && width > 0; i-- {
		d := open[i]
		if d.mark != mark {
			continue
		}
		// CommonMark's rule of three keeps intraword runs from pairing
		// with incompatible delimiters.
		if mark != '~' && (d.canClose || canOpen) && (d.width+width)%3 == 0 && (d.width%3 != 0 || width%3 != 0) {
			continue
		}
		n := min(d.width, width)
		width -= n
		open = open[:i+1]
		open[i].width -= n
		if open[i].width == 0 {
			open = open[:i]
		}
	}
	return open, width
}
