package feishu

import (
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type postNode struct {
	Tag       string  `json:"tag"`
	Text      *string `json:"text,omitempty"`
	EmojiType string  `json:"emoji_type,omitempty"`
}

func richText(text string) string {
	nodes := inlineSmileNodes(text)
	if nodes == nil {
		tag := "text"
		if text != "" && nativePostMarkdown(text) {
			tag = "md"
		}
		nodes = []postNode{{Tag: tag, Text: &text}}
	}
	post := map[string]struct {
		Content [][]postNode `json:"content"`
	}{"zh_cn": {Content: [][]postNode{nodes}}}
	content, _ := json.Marshal(post)
	return string(content)
}

const inlineSmileMarker = ":feishu-SMILE:"

func inlineSmileNodes(text string) []postNode {
	if !strings.Contains(text, inlineSmileMarker) || strings.HasPrefix(text, "    ") || !utf8.ValidString(text) {
		return nil
	}
	var nodes []postNode
	for rest := text; ; {
		before, after, found := strings.Cut(rest, inlineSmileMarker)
		// Keep the preview to one line of plain text. The allowlist excludes
		// punctuation, address syntax, escapes and other marker spellings.
		if strings.ContainsFunc(before, func(r rune) bool {
			return r != ' ' && !unicode.IsLetter(r) && !unicode.IsNumber(r) &&
				!unicode.IsMark(r) && !unicode.Is(unicode.So, r) && r != '\u200d'
		}) {
			return nil
		}
		if before != "" {
			nodes = append(nodes, postNode{Tag: "text", Text: &before})
		}
		if !found {
			return nodes
		}
		if (before != "" && !strings.HasSuffix(before, " ")) ||
			(after != "" && !strings.HasPrefix(after, " ")) {
			return nil
		}
		nodes = append(nodes, postNode{Tag: "emotion", EmojiType: "SMILE"})
		rest = after
	}
}

var (
	imageSyntax       = regexp.MustCompile(`!\\*\[`)
	inlineWeb         = regexp.MustCompile(`^\[[^\[\]<>\r\n\\]+\]\(([^\s()<>"'\[\]\\]+)\)`)
	mapTypePrefix     = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])map$`)
	mapTypeSuffix     = regexp.MustCompile(`^\[string\]int\b`)
	sliceType         = regexp.MustCompile(`^\[\]string\b`)
	numericIndex      = regexp.MustCompile(`^\[[0-9]+\]`)
	numericComparison = regexp.MustCompile(`^<=?[ 	]+[0-9]`)
	angleWeb          = regexp.MustCompile(`^<([^\s<>"'\\]+)>`)
	bareAddress       = regexp.MustCompile("(?i)(?:[a-z][a-z0-9+.-]*://|www\\.|(?:javascript|vbscript|data|mailto|file|tel):)[^\\s<>\"'`]*")
	emailLike         = regexp.MustCompile(`[\pL\pN._%+-]+@[\pL\pN.-]+\.[\pL\pN]+`)
	webHost           = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*\.?$`)
)

// Apply the same checks inside code and after backslashes. Feishu's extension
// parsing order is unspecified. Decline entities rather than forwarding a
// string that may acquire active syntax if Feishu decodes it before parsing.
func nativePostMarkdown(text string) bool {
	if html.UnescapeString(text) != text || imageSyntax.MatchString(text) || emailLike.MatchString(text) {
		return false
	}
	for rest := text; ; {
		i := strings.IndexAny(rest, "[<")
		if i < 0 {
			return barePostAddresses(rest)
		}
		if !barePostAddresses(rest[:i]) {
			return false
		}
		if rest[i] == '[' {
			literal := sliceType.FindString(rest[i:])
			if literal == "" && mapTypePrefix.MatchString(rest[:i]) {
				literal = mapTypeSuffix.FindString(rest[i:])
			}
			if literal != "" {
				after := rest[i+len(literal):]
				// Keep scanning the rest of the original payload, even in code.
				if next := strings.TrimLeftFunc(after, unicode.IsSpace); next == "" || !strings.ContainsRune("([:\\", rune(next[0])) {
					rest = after
					continue
				}
			}
		}
		if i > 0 {
			before := rest[i-1]
			if rest[i] == '[' && (before >= 'a' && before <= 'z' || before >= 'A' && before <= 'Z' ||
				before >= '0' && before <= '9' || before == '_') {
				if index := numericIndex.FindString(rest[i:]); index != "" {
					after := rest[i+len(index):]
					// A numeric label can still introduce a link or reference.
					if next := strings.TrimLeftFunc(after, unicode.IsSpace); next == "" || !strings.ContainsRune("([:", rune(next[0])) {
						rest = after
						continue
					}
				}
			}
			if (before == ' ' || before == '\t') && numericComparison.MatchString(rest[i:]) {
				rest = rest[i+1:]
				continue
			}
		}
		// Unknown bracket or angle syntax includes reference definitions,
		// raw HTML, mentions, and destinations outside the supported subset.
		pattern := inlineWeb
		if rest[i] == '<' {
			pattern = angleWeb
		}
		match := pattern.FindStringSubmatch(rest[i:])
		if match == nil || !postWebURL(match[1]) {
			return false
		}
		rest = rest[i+len(match[0]):]
	}
}

func barePostAddresses(text string) bool {
	for _, address := range bareAddress.FindAllString(text, -1) {
		address = strings.TrimRight(address, ")]")
		if strings.HasPrefix(strings.ToLower(address), "www.") {
			address = "https://" + address
		}
		if !postWebURL(address) {
			return false
		}
	}
	return true
}

func postWebURL(raw string) bool {
	if strings.ContainsAny(raw, "\\<>\"'`") || strings.ContainsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil ||
		!webHost.MatchString(u.Hostname()) || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n != 0
	}
	return true
}
