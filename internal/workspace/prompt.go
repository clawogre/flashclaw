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
	"unicode/utf8"
)

const (
	defaultPromptPath = "prompts/DEFAULT.md"
	maxPromptBytes    = 64 << 10
)

//go:embed FLASHCLAW.md
var telegramPrompt string

// TelegramPrompt appends the shipped Bot instructions to the workspace prompt.
func TelegramPrompt(prompt string) string {
	return TelegramPromptWithData(prompt, "")
}

// TelegramPromptWithData updates the staging location without changing the
// logical attachment directive format at the Telegram boundary.
func TelegramPromptWithData(prompt, dataDir string) string {
	rules := telegramPrompt
	if dataDir != "" {
		stage := strconv.Quote(filepath.Join(dataDir, "media", "outbound"))
		rules = strings.Replace(rules, "Stage the requested files under `media/outbound/`", "Stage the requested files under "+stage, 1)
		rules = strings.Replace(rules, "Paths are relative to the workspace.", "In the directive, use the logical `media/outbound/` prefix, not the absolute staging path.", 1)
	}
	return prompt + "\n\n" + rules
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
