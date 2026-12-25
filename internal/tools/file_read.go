package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxFileBytes     = 1 << 20
	defaultTextChars = 5000
	maxTextChars     = 20000
)

type ReadArgs struct {
	Path      string  `json:"path"`
	StartLine *int    `json:"start_line"`
	StartChar *int    `json:"start_char"`
	StartText *string `json:"start_text"`
	MaxChars  *int    `json:"max_chars"`
}

type position struct {
	line, char *int
	text       *string
}

type textResult struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	NextChar  int    `json:"next_char,omitempty"`
	Version   string `json:"version"`
}

func readFile(workspace string, a ReadArgs) (any, error) {
	path, err := workspaceFilePath(workspace, a.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve read path: %w", err)
	}
	pos := position{a.StartLine, a.StartChar, a.StartText}
	if err := pos.validate(); err != nil {
		return nil, err
	}
	limit, err := textLimit(a.MaxChars)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if err := checkReadable(info); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|nonblockingRead, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, _, err := readText(f)
	if err != nil {
		return nil, err
	}
	return excerpt(data, pos, limit)
}

func workspaceFilePath(workspace, path string) (string, error) {
	if path == "" {
		return "", invalidArgumentsError("path is required")
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	if filepath.VolumeName(path) != "" {
		return "", invalidArgumentsError("path must be absolute or relative to the workspace")
	}
	if workspace == "" {
		workspace = "."
	}
	// Keep x/../y intact so the OS resolves .. after following a symlink at x.
	return workspace + string(os.PathSeparator) + path, nil
}

func checkReadable(info os.FileInfo) error {
	if !info.Mode().IsRegular() {
		return errors.New("path must be a regular file")
	}
	if info.Size() > maxFileBytes {
		return errors.New("file exceeds the 1 MiB byte limit")
	}
	return nil
}

func readText(f *os.File) ([]byte, os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if err := checkReadable(info); err != nil {
		return nil, nil, err
	}
	// Some regular files, such as procfs entries, report a size unrelated to
	// their contents. Always enforce the byte limit on the descriptor as well.
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxFileBytes {
		return nil, nil, errors.New("file exceeds the 1 MiB byte limit")
	}
	if err := checkText(string(data)); err != nil {
		return nil, nil, err
	}
	return data, info, nil
}

func checkText(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("not valid UTF-8 text")
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return errors.New("not plain text: disallowed control character")
		}
	}
	return nil
}

func textLimit(n *int) (int, error) {
	if n == nil {
		return defaultTextChars, nil
	}
	if *n < 1 || *n > maxTextChars {
		return 0, invalidArgumentsError(fmt.Sprintf("max_chars must be between 1 and %d", maxTextChars))
	}
	return *n, nil
}

func (p position) present() bool { return p.line != nil || p.char != nil || p.text != nil }

func (p position) validate() error {
	n := 0
	if p.line != nil {
		n++
	}
	if p.char != nil {
		n++
	}
	if p.text != nil {
		n++
	}
	if n > 1 {
		return invalidArgumentsError("choose at most one of start_line, start_char and start_text")
	}
	if p.line != nil && *p.line < 1 {
		return invalidArgumentsError("start_line must be positive")
	}
	if p.char != nil && *p.char < 1 {
		return invalidArgumentsError("start_char must be positive")
	}
	if p.text != nil {
		if *p.text == "" {
			return invalidArgumentsError("start_text must not be empty")
		}
		if err := checkText(*p.text); err != nil {
			return fmt.Errorf("invalid start_text: %w", err)
		}
	}
	return nil
}

func (p position) offset(s string, allowEndChar bool) (int, error) {
	switch {
	case p.line != nil:
		offset := 0
		for line := 1; line < *p.line; line++ {
			i := strings.IndexByte(s[offset:], '\n')
			if i == -1 {
				return 0, errors.New("start_line is outside the file")
			}
			offset += i + 1
		}
		return offset, nil
	case p.char != nil:
		i := 1
		for offset := range s {
			if i == *p.char {
				return offset, nil
			}
			i++
		}
		if allowEndChar && i == *p.char {
			return len(s), nil
		}
		return 0, errors.New("start_char is outside the file")
	case p.text != nil:
		first := strings.Index(s, *p.text)
		if first < 0 {
			return 0, errors.New("start_text was not found")
		}
		// Count overlapping matches too (e.g. ana in banana).
		if strings.Contains(s[first+1:], *p.text) {
			return 0, errors.New("start_text is not unique")
		}
		return first, nil
	default:
		return 0, nil
	}
}

func excerpt(data []byte, p position, limit int) (textResult, error) {
	s := string(data)
	start, err := p.offset(s, false)
	if err != nil {
		return textResult{}, err
	}
	out := textResult{Content: s[start:], Version: versionToken(sha256.Sum256(data))}
	n := 0
	for offset := range out.Content {
		if n == limit {
			out.Content = out.Content[:offset]
			out.Truncated = true
			out.NextChar = utf8.RuneCountInString(s[:start]) + n + 1
			break
		}
		n++
	}
	return out, nil
}

func versionToken(sum [sha256.Size]byte) string { return hex.EncodeToString(sum[:4]) }
