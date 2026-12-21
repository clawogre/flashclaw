package tools

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// MaxTelegramUploadBytes is the hosted Bot API sendDocument limit.
// https://core.telegram.org/bots/api#senddocument
const MaxTelegramUploadBytes = 50_000_000

const inboundDocumentFallback = "document.bin"

func inboundDocumentName(original string) string {
	const maxNameBytes = 255 // Common filesystem component limit, in bytes.
	name := original[strings.LastIndexAny(original, `/\`)+1:]
	if len(name) > maxNameBytes || name == "." || strings.TrimSpace(name) == "" ||
		strings.Contains(name, ":") || strings.ContainsFunc(name, invalidActivityRune) {
		return inboundDocumentFallback
	}
	if _, err := filepath.Localize(name); err != nil {
		return inboundDocumentFallback
	}
	if runtime.GOOS == "windows" && (strings.ContainsAny(name, `<>"|?*`) || strings.TrimRight(name, " .") != name) {
		return inboundDocumentFallback
	}
	return name
}

// SaveTelegramInbound publishes a complete attachment under the given second.
// fallbackStem is a generated name for an unnamed ordinary video only.
// If track is set, the caller must finish the staged file with the receipt outcome.
func SaveTelegramInbound(workspace string, at time.Time, kind, fileName, fallbackStem string, src io.Reader, maxBytes, expectedBytes int64, admit func(string) error, track func(func(bool))) (string, error) {
	var name string
	useDocumentName := false
	switch kind {
	case "photo":
		name = "photo.jpg"
	case "voice":
		switch ext := strings.ToLower(filepath.Ext(fileName)); ext {
		case ".oga", ".ogg", ".opus", ".m4a", ".mp3":
			name = "voice" + ext
		default:
			name = "voice.bin"
		}
	case "video", "video_note":
		ext := strings.ToLower(filepath.Ext(fileName))
		switch ext {
		case ".mp4", ".mov", ".webm", ".mkv", ".m4v", ".avi":
		default:
			ext = ".bin"
		}
		name = kind + ext
		if kind == "video" {
			if fallbackStem != "" {
				if candidate := fallbackStem + ext; inboundDocumentName(candidate) == candidate {
					name = candidate
				}
			} else if ext != ".bin" {
				if original := inboundDocumentName(fileName); original != inboundDocumentFallback {
					name = original
				}
			}
		}
	default:
		useDocumentName = true
		name = inboundDocumentName(fileName)
	}
	inbound, err := openMediaDir(workspace, "inbound", true)
	if err != nil {
		return "", err
	}
	defer inbound.Close()
	return publishInbound(inbound, at, name, src, maxBytes, expectedBytes, useDocumentName, admit, nil, track)
}

var ErrOutboundOriginalTooLarge = errors.New("outbound original exceeds the upload limit")

// IsManagedOutboundPath recognizes the relative media/outbound namespace.
// Ignore empty and dot components for routing only. Do not clean the path:
// resolving a symlink followed by .. is the filesystem's job.
func IsManagedOutboundPath(name string) bool {
	name = filepath.ToSlash(name)
	if strings.HasPrefix(name, "/") || filepath.VolumeName(name) != "" {
		return false
	}
	media := false
	for component := range strings.SplitSeq(name, "/") {
		if component == "" || component == "." {
			continue
		}
		if media {
			return component == "outbound"
		}
		if component != "media" {
			return false
		}
		media = true
	}
	return false
}

// OpenOutboundOriginal opens the requested local original, following links as
// for other user files. Do not clean away a '..' that comes after a symlink.
func OpenOutboundOriginal(base, path string, maxBytes int64) (*os.File, os.FileInfo, error) {
	if path == "" {
		return nil, nil, errors.New("missing attachment path")
	}
	if IsManagedOutboundPath(path) {
		if base == "" {
			return nil, nil, errors.New("attachment data root unavailable")
		}
		root, err := os.OpenRoot(base)
		if err != nil {
			return nil, nil, err
		}
		defer root.Close()
		return OpenOutboundOriginalAt(root, path, maxBytes)
	}
	if rest, ok := strings.CutPrefix(filepath.ToSlash(path), "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
		path = home + string(os.PathSeparator) + rest
	}
	path = filepath.FromSlash(path)
	if runtime.GOOS == "windows" && strings.HasPrefix(path, `\\`) {
		return nil, nil, errors.New("attachment must be a local file")
	}
	if !filepath.IsAbs(path) {
		if base == "" {
			return nil, nil, errors.New("attachment workspace is unavailable")
		}
		path = base + string(os.PathSeparator) + path
	}
	return openOutboundOriginal(path, maxBytes, os.Stat, os.OpenFile)
}

// OpenOutboundOriginalAt keeps managed logical names relative to the supplied
// data root, even when the path contains links.
func OpenOutboundOriginalAt(root *os.Root, name string, maxBytes int64) (*os.File, os.FileInfo, error) {
	return openOutboundOriginal(filepath.FromSlash(name), maxBytes, root.Stat, root.OpenFile)
}

func openOutboundOriginal(name string, maxBytes int64, stat func(string) (os.FileInfo, error), open func(string, int, os.FileMode) (*os.File, error)) (*os.File, os.FileInfo, error) {
	expected, err := stat(name)
	if err != nil {
		return nil, nil, err
	}
	if !expected.Mode().IsRegular() {
		return nil, nil, errors.New("attachment must be a regular file")
	}
	if expected.Size() > maxBytes {
		return nil, nil, ErrOutboundOriginalTooLarge
	}
	f, err := open(name, os.O_RDONLY|nonblockingRead, 0)
	if err != nil {
		return nil, nil, err
	}
	actual, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(expected, actual) {
		_ = f.Close()
		return nil, nil, errors.New("attachment changed while opening it")
	}
	if actual.Size() > maxBytes {
		_ = f.Close()
		return nil, nil, ErrOutboundOriginalTooLarge
	}
	return f, actual, nil
}

func openMediaDir(workspace, direction string, create bool) (*os.Root, error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	return openMediaSubdir(root, direction, create)
}

// openMediaSubdir takes ownership of root.
func openMediaSubdir(root *os.Root, direction string, create bool) (*os.Root, error) {
	for _, name := range []string{"media", direction} {
		if create {
			if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				_ = root.Close()
				return nil, err
			}
		}
		child, _, err := openChildDir(root, name)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		root = child
	}
	return root, nil
}

// CheckTelegramInbound verifies that a saved metadata path still names a readable staged file.
func CheckTelegramInbound(workspace, path string) error {
	if filepath.IsAbs(path) {
		base, err := filepath.Abs(workspace)
		if err != nil {
			return err
		}
		path, err = filepath.Rel(base, path)
		if err != nil {
			return err
		}
	}
	path = filepath.ToSlash(path)
	name, ok := strings.CutPrefix(path, "media/inbound/")
	if !ok || !fs.ValidPath(name) {
		return errors.New("invalid inbound path")
	}
	dir, leaf, ok := strings.Cut(name, "/")
	if !ok || strings.Contains(leaf, "/") {
		return errors.New("invalid inbound file")
	}
	root, err := openMediaDir(workspace, "inbound", false)
	if err != nil {
		return err
	}
	defer root.Close()
	child, _, err := openChildDir(root, dir)
	if err != nil {
		return err
	}
	defer child.Close()
	f, err := openRootedRegular(child, leaf, os.O_RDONLY, func(info os.FileInfo) error {
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return errors.New("unavailable inbound file")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return f.Close()
}
