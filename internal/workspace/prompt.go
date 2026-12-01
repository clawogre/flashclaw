package workspace

import (
	"bytes"
	_ "embed"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"unicode/utf8"
)

const (
	defaultPromptPath = "prompts/DEFAULT.md"
	maxPromptBytes    = 64 << 10
)

//go:embed FLASHCLAW.md
var telegramPromptSource string

var telegramPrompt = template.Must(template.New("FLASHCLAW.md").Parse(telegramPromptSource))

type telegramPromptLayout struct {
	AttachmentStagingPath    string
	AttachmentDirectivePaths string
}

// TelegramPrompt appends the shipped Bot instructions to the workspace prompt.
func TelegramPrompt(prompt string) string {
	return TelegramPromptWithData(prompt, "")
}

// TelegramPromptWithData updates the staging location without changing the
// logical attachment directive format at the Telegram boundary.
func TelegramPromptWithData(prompt, dataDir string) string {
	layout := telegramPromptLayout{
		AttachmentStagingPath:    "`media/outbound/`",
		AttachmentDirectivePaths: "Paths are relative to the workspace.",
	}
	if dataDir != "" {
		layout.AttachmentStagingPath = strconv.Quote(filepath.Join(dataDir, "media", "outbound"))
		layout.AttachmentDirectivePaths = "In the directive, use the logical `media/outbound/` prefix, not the absolute staging path."
	}
	var out strings.Builder
	out.WriteString(prompt)
	out.WriteString("\n\n")
	if err := telegramPrompt.Execute(&out, layout); err != nil {
		// The embedded template and its fields are part of this binary.
		panic(err)
	}
	return out.String()
}

// ReadDefaultPrompt loads the workspace's system prompt as UTF-8 Markdown.
// It returns the bytes as written, including indentation and newlines.
func ReadDefaultPrompt(dir string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", errors.New("cannot open workspace directory")
	}
	defer root.Close()
	info, err := root.Stat(defaultPromptPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("workspace is missing " + defaultPromptPath)
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New(defaultPromptPath + " must be a readable regular file inside the workspace")
	}
	f, err := root.Open(defaultPromptPath)
	if err != nil {
		return "", errors.New("cannot open workspace " + defaultPromptPath)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPromptBytes+1))
	if err != nil {
		return "", errors.New("cannot read workspace " + defaultPromptPath)
	}
	if len(data) > maxPromptBytes {
		return "", errors.New(defaultPromptPath + " exceeds 64 KiB")
	}
	if !utf8.Valid(data) || len(bytes.TrimSpace(data)) == 0 {
		return "", errors.New(defaultPromptPath + " must be non-empty UTF-8 text")
	}
	return string(data), nil
}
