package telegram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

var errVisualLocalPath = errors.New("local image path is not permitted or readable")

type localVisualProtectedKey struct{}

func permittedLocalVisualSuffix(path string) bool {
	if !filepath.IsLocal(path) || strings.ContainsAny(path, "\\:") || strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	names := strings.Split(path, "/")
	for _, name := range names {
		if name == "" || strings.HasPrefix(name, ".") {
			return false
		}
	}
	switch strings.ToLower(names[0]) {
	case "data", "media", "image", "memory", "database", "queue", "credentials", "codex", "traces", "flashclaw.yaml":
		return false
	}
	return true
}

func withinVisualPath(path, blocked string) bool {
	rel, err := filepath.Rel(blocked, path)
	return err == nil && filepath.IsLocal(rel)
}

func (m *mediaTransport) openLocalVisualFile(path string) (*os.File, error) {
	if m.workspace == "" {
		return nil, errVisualLocalPath
	}
	workspace, err := filepath.Abs(m.workspace)
	if err != nil {
		return nil, errVisualLocalPath
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, errVisualLocalPath
	}
	if filepath.IsAbs(path) {
		if filepath.Clean(path) != path {
			return nil, errVisualLocalPath
		}
		path, err = filepath.Rel(resolved, path)
		if err != nil {
			return nil, errVisualLocalPath
		}
	}
	if !permittedLocalVisualSuffix(path) {
		return nil, errVisualLocalPath
	}
	runtimePaths := append([]string{m.dataDir}, m.localVisualProtected...)
	for _, private := range runtimePaths {
		if private == "" {
			continue
		}
		absolute, err := filepath.Abs(private)
		if err != nil {
			return nil, errVisualLocalPath
		}
		if withinVisualPath(filepath.Join(workspace, path), absolute) || withinVisualPath(filepath.Join(resolved, path), absolute) {
			return nil, errVisualLocalPath
		}
		if canonical, err := filepath.EvalSymlinks(absolute); err == nil {
			if withinVisualPath(filepath.Join(resolved, path), canonical) {
				return nil, errVisualLocalPath
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, errVisualLocalPath
		}
	}

	return openWorkspaceVisualFile(resolved, path)
}

func (m *mediaTransport) receiveLocalVisualImage(ctx context.Context, path string) (string, error) {
	if m == nil || m.images == nil {
		return "", vision.ErrImageStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	if err := acquireMediaSlot(ctx, m.slots); err != nil {
		return "", errVisualLocalPath
	}
	defer func() { <-m.slots }()
	file, err := m.openLocalVisualFile(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxDownloadBytes+1))
	if err != nil || ctx.Err() != nil {
		return "", errVisualLocalPath
	}
	if len(data) > maxDownloadBytes {
		return "", vision.ErrSourceSafetyLimit
	}
	id, err := m.images.Put(ctx, bytes.NewReader(data))
	if errors.Is(err, vision.ErrInvalidImage) || errors.Is(err, vision.ErrSourceSafetyLimit) ||
		errors.Is(err, vision.ErrUnsupportedFormat) || errors.Is(err, vision.ErrWebPDepth) ||
		errors.Is(err, vision.ErrImageLimit) || errors.Is(err, vision.ErrImageStoreUnavailable) {
		return "", err
	}
	if err != nil {
		return "", errVisualLocalPath
	}
	return id, nil
}
