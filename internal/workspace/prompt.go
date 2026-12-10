package workspace

import (
	"bytes"
	_ "embed"
	"errors"
	"io"
	"os"
	"unicode/utf8"
)

const (
	defaultPromptPath = "prompts/DEFAULT.md"
	maxPromptBytes    = 64 << 10
)

//go:embed FLASHCLAW.md
var sharedPromptSource string

//go:embed FLASHCLAW_FEISHU.md
var feishuPromptSource string

//go:embed FLASHCLAW_TELEGRAM.md
var telegramPromptSource string

// TelegramPrompt appends the shared instructions and the Telegram supplement.
func TelegramPrompt(prompt string) string {
	return composePrompt(prompt, telegramPromptSource)
}

// FeishuPrompt appends the shared instructions and the Feishu supplement.
func FeishuPrompt(prompt string) string {
	return composePrompt(prompt, feishuPromptSource)
}

func composePrompt(prompt, channel string) string {
	return prompt + "\n\n" + sharedPromptSource + "\n" + channel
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
