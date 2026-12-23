package workspace

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"
	"unicode/utf8"
)

const (
	defaultPromptPath = "prompts/DEFAULT.md"
	maxPromptBytes    = 64 << 10
)

//go:embed FLASHCLAW.md.tmpl
var sharedPromptSource string

//go:embed FLASHCLAW_FEISHU.md
var feishuPromptSource string

//go:embed FLASHCLAW_TELEGRAM.md
var telegramPromptSource string

var sharedPromptTemplate = template.Must(template.New("FLASHCLAW.md").Parse(sharedPromptSource))

// WithSharedPrompt appends the normal-mode rules and runtime paths. Only the
// bundled template is evaluated; workspace-authored prompts remain literal.
func WithSharedPrompt(prompt string, layout Layout, sourceDir string) (string, error) {
	env := struct{ DataDir, SkillDataDir, SourceDir string }{
		DataDir: layout.DataDir, SkillDataDir: filepath.Join(layout.DataDir, "skills"), SourceDir: sourceDir,
	}
	var rendered strings.Builder
	if err := sharedPromptTemplate.Execute(&rendered, env); err != nil {
		return "", fmt.Errorf("render FlashClaw common prompt: %w", err)
	}
	return prompt + "\n\n" + strings.TrimSuffix(rendered.String(), "\n"), nil
}

// TelegramPrompt appends the Telegram supplement to the normal-mode prompt.
func TelegramPrompt(prompt string) string {
	return prompt + "\n\n" + telegramPromptSource
}

// FeishuPrompt appends the Feishu supplement to the normal-mode prompt.
func FeishuPrompt(prompt string) string {
	return prompt + "\n\n" + feishuPromptSource
}

// IncognitoChannelPrompt retains only the Telegram supplement. Feishu does not
// add a supplement, and neither channel inherits the shared prompt.
func IncognitoChannelPrompt(channel string) string {
	if channel == "telegram" {
		return telegramPromptSource
	}
	return ""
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

// PromptNames lists selectable top-level Markdown files in filename order.
func PromptNames(dir string) ([]string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), "prompts")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !validPromptName(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		if _, err := readPrompt(root, entry.Name()); err == nil {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func validPromptName(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, "/\\") && strings.EqualFold(path.Ext(name), ".md")
}

// SelectedPrompts snapshots explicitly selected files, with no implicit fallback.
func SelectedPrompts(dir string, names []string) (string, error) {
	if len(names) == 0 {
		return "", nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	var prompt strings.Builder
	for _, name := range names {
		text, err := readPrompt(root, name)
		if err != nil {
			return "", fmt.Errorf("read selected prompt %q: %w", name, err)
		}
		if prompt.Len() != 0 {
			prompt.WriteString("\n\n")
		}
		prompt.WriteString(text)
	}
	return prompt.String(), nil
}

func readPrompt(root *os.Root, name string) (string, error) {
	invalid := errors.New("expected a readable, nonempty UTF-8 Markdown file (at most 64 KiB)")
	if !validPromptName(name) {
		return "", invalid
	}
	filename := path.Join("prompts", name)
	info, err := root.Lstat(filename)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", invalid
	}
	f, err := root.Open(filename)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPromptBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxPromptBytes || !utf8.Valid(data) || len(bytes.TrimSpace(data)) == 0 {
		return "", invalid
	}
	return string(data), nil
}
