package artifact

import "strings"

// AuthoredText separates prose from quoted blocks and code examples. It is
// provenance for interpretation, not a decision that the prose requests delivery.
func AuthoredText(body string) string {
	var fenceWidth int
	var fence byte
	var lines []string
	for line := range strings.SplitSeq(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			mark := trimmed[0]
			width := len(trimmed) - len(strings.TrimLeft(trimmed, string(mark)))
			if fence == 0 {
				fence, fenceWidth = mark, width
			} else if fence == mark && width >= fenceWidth && width == len(trimmed) {
				fence = 0
			}
			continue
		}
		if fence == 0 && trimmed != "" && !strings.HasPrefix(trimmed, ">") && !strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "\t") {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, "\n")
}
