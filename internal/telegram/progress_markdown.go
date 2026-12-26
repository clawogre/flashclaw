package telegram

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

var (
	progressTimestamp = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}:[0-9]{2} `)
	// Match simple inline links with a bare destination, allowing one level
	// of parentheses in the URL. Other bracket syntax stays escaped.
	progressInlineLink = regexp.MustCompile(`^\[[^\[\]<>\\\x60]+\]\((?:[^()<>\\\x60[:space:]]|\([^()<>\\\x60[:space:]]*\))+\)`)
	progressBlockStart = regexp.MustCompile(`^(?:([0-9]{1,9})[.)]|[#>~+:-]|\*(?:[ \t]|$)|(?:[* \t]{3,}|[_ \t]{3,})$)`)
)

type progressFormatting struct {
	Literal     []int `json:"literal,omitempty"`
	Summary     []int `json:"summary,omitempty"`
	InvalidTool []int `json:"invalid_tool,omitempty"`
}

func richProgress(text string, formatting progressFormatting) models.InputRichMessage {
	literalLines, summaryLines, invalidLines := formatting.Literal, formatting.Summary, formatting.InvalidTool
	var markdown strings.Builder
	for i, line := range strings.Split(text, "\n") {
		if i > 0 {
			markdown.WriteString("  \n")
		}
		markdown.WriteString("> ")
		if len(summaryLines) != 0 && summaryLines[0] == i {
			summaryLines = summaryLines[1:]
		} else {
			line = strings.TrimSpace(turnprogress.SingleLine(line))
		}
		if stamp := progressTimestamp.FindString(line); stamp != "" {
			markdown.WriteByte('`')
			markdown.WriteString(stamp[:len(stamp)-1])
			markdown.WriteString("` ")
			line = line[len(stamp):]
		} else if mark := progressBlockStart.FindStringSubmatch(line); mark != nil {
			// Earlier snapshots may have no timestamp or event prefix.
			pos := len(mark[1])
			markdown.WriteString(line[:pos])
			markdown.WriteByte('\\')
			markdown.WriteByte(line[pos])
			line = line[pos+1:]
		}
		if len(invalidLines) != 0 && invalidLines[0] == i {
			invalidLines = invalidLines[1:]
			markdown.WriteString(line) // already escaped by InvalidToolCallLine
		} else if len(literalLines) != 0 && literalLines[0] == i {
			literalLines = literalLines[1:]
			for _, r := range line {
				if strings.ContainsRune("\\[]<>&|$`*_~=", r) {
					markdown.WriteByte('\\')
				}
				markdown.WriteRune(r)
			}
		} else {
			writeProgressInline(&markdown, line)
		}
	}
	return models.InputRichMessage{Markdown: markdown.String()}
}

// Keep complete code spans intact and resolve unmatched backticks within this
// line, so they cannot consume the timestamp or hard break of the next line.
func writeProgressInline(out *strings.Builder, line string) {
	for len(line) > 0 {
		// Keep backslash-escaped backticks from opening a code span.
		if line[0] == '\\' && len(line) > 1 {
			switch line[1] {
			case '\\':
				out.WriteString(`\\\\`)
				line = line[2:]
				continue
			case '`':
				out.WriteString("\\\\\\`")
				line = line[2:]
				continue
			}
		}
		if line[0] == '[' {
			if link := progressInlineLink.FindString(line); link != "" {
				out.WriteString(link)
				line = line[len(link):]
				continue
			}
		}
		// Consume image and escaped link openers before checking for links.
		if strings.HasPrefix(line, "![") || strings.HasPrefix(line, "\\[") {
			if line[0] == '\\' {
				out.WriteByte('\\')
			}
			out.WriteByte(line[0])
			out.WriteString(`\[`)
			line = line[2:]
			continue
		}
		if line[0] != '`' {
			if strings.ContainsRune("\\[]<>&|$", rune(line[0])) {
				out.WriteByte('\\')
			}
			out.WriteByte(line[0])
			line = line[1:]
			continue
		}
		width := len(line) - len(strings.TrimLeft(line, "`"))
		if end := progressCodeEnd(line, width); end != 0 {
			out.WriteString(line[:end])
			line = line[end:]
			continue
		}
		for range width {
			out.WriteString("\\`")
		}
		line = line[width:]
	}
}

func progressCodeEnd(line string, width int) int {
	for end := width; end < len(line); {
		offset := strings.IndexByte(line[end:], '`')
		if offset < 0 {
			break
		}
		start := end + offset
		rest := line[start:]
		end = len(line) - len(strings.TrimLeft(rest, "`"))
		if end-start == width {
			return end
		}
	}
	return 0
}

func sendRichProgress(ctx context.Context, b *bot.Bot, key conversation.Key, rich models.InputRichMessage) (*models.Message, error) {
	return b.SendRichMessage(ctx, &bot.SendRichMessageParams{
		ChatID: key.ChatID, MessageThreadID: key.ThreadID, RichMessage: rich,
	})
}

type richProgressEditKey struct{}

func editRichProgress(ctx context.Context, b *bot.Bot, key conversation.Key, id int, rich models.InputRichMessage) (*models.Message, error) {
	return b.EditMessageText(context.WithValue(ctx, richProgressEditKey{}, true), &bot.EditMessageTextParams{
		ChatID: key.ChatID, MessageID: id, RichMessage: &rich,
	})
}

// The SDK's edit parameters always serialize text, including an empty string.
// Keep its request and response handling while dropping that multipart field.
func omitProgressEditText(req *http.Request) (*http.Request, error) {
	defer req.Body.Close()
	// MultipartReader marks its request as consumed for ParseMultipartForm.
	// Read from a clone so that marker does not leak to the rebuilt request.
	form, err := req.Clone(req.Context()).MultipartReader()
	if err != nil {
		return nil, fmt.Errorf("read rich progress edit form: %w", err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for {
		part, err := form.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read rich progress edit field: %w", err)
		}
		if part.FormName() == "text" {
			continue
		}
		field, err := writer.CreatePart(part.Header)
		if err != nil {
			return nil, fmt.Errorf("create rich progress edit field: %w", err)
		}
		if _, err := io.Copy(field, part); err != nil {
			return nil, fmt.Errorf("copy rich progress edit field: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close rich progress edit form: %w", err)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Body = io.NopCloser(&body)
	req.ContentLength = int64(body.Len())
	req.GetBody = nil
	return req, nil
}
