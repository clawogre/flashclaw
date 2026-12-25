package tools

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"flashclaw/internal/vision"
)

const maxImportImageBytes = 20 << 20

var importImage = Definition{
	Name:        "import_image",
	Description: "Register a local image relevant to the current task, including scheduled tasks. Use a literal absolute or workspace-relative path readable by the service account. Returns an image ID only. Call get_image with that ID to view it.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["path"],"properties":{"path":{"type":"string","minLength":1}}}`),
}

type imageImportWorkspaceKey struct{}

// WithImageImportWorkspace supplies the working directory for turn-only imports.
func WithImageImportWorkspace(ctx context.Context, workspace string) context.Context {
	return context.WithValue(ctx, imageImportWorkspaceKey{}, workspace)
}

// WithScopedImageImport binds local import to a transport-authorized turn.
func WithScopedImageImport(ctx context.Context, store vision.Storage, workspace string, authorize, prepareWrite func(context.Context) error) context.Context {
	ctx = WithImageImportWorkspace(ctx, workspace)
	return withTurnTool(ctx, turnTool{def: importImage, execute: func(ctx context.Context, args string) TurnResult {
		if err := authorize(ctx); err != nil {
			return TurnResult{Output: resultJSON(nil, errors.New("image_store_unavailable"))}
		}
		return importImageResult(ctx, store, nil, prepareWrite, args)
	}})
}

func importImageResult(ctx context.Context, store vision.Storage, base ToolSet, prepareWrite func(context.Context) error, args string) TurnResult {
	output := func(code string) TurnResult {
		return TurnResult{Output: resultJSON(nil, errors.New(code))}
	}
	var input struct {
		Path string `json:"path"`
	}
	if len(args) > 1<<20 || jsonv2.Unmarshal([]byte(args), &input, jsonv2.RejectUnknownMembers(true)) != nil ||
		strings.TrimSpace(input.Path) == "" || strings.Contains(input.Path, "://") {
		reportInvalidArguments(ctx)
		return output("invalid_path")
	}
	workspace, _ := ctx.Value(imageImportWorkspaceKey{}).(string)
	path := input.Path
	if registry, ok := base.(*Registry); ok && registry != nil {
		if workspace == "" {
			workspace = registry.workspace
		}
		path = registry.readPath(path)
	}
	if !filepath.IsAbs(path) && workspace == "" {
		return output("workspace_unavailable")
	}
	path, err := workspaceFilePath(workspace, path)
	if err != nil {
		reportInvalidArguments(ctx)
		return output("invalid_path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return output(imageImportReadError(err))
	}
	if !info.Mode().IsRegular() {
		return output("not_regular_file")
	}
	if info.Size() > maxImportImageBytes {
		return output("image_too_large")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|nonblockingRead, 0)
	if err != nil {
		return output(imageImportReadError(err))
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return output("image_unreadable")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxImportImageBytes+1))
	if err != nil {
		return output(imageImportReadError(err))
	}
	if len(data) > maxImportImageBytes {
		return output("image_too_large")
	}
	id, err := store.PutWithPreparation(ctx, bytes.NewReader(data), prepareWrite)
	switch {
	case errors.Is(err, vision.ErrImageLimit), errors.Is(err, vision.ErrSourceSafetyLimit):
		return output("image_too_large")
	case errors.Is(err, vision.ErrUnsupportedFormat), errors.Is(err, vision.ErrWebPDepth):
		return output("unsupported_image")
	case errors.Is(err, vision.ErrInvalidImage):
		return output("invalid_image")
	case err != nil:
		return output("image_store_unavailable")
	}
	reportActivity(ctx, importImage.Name, activityPreview(input.Path))
	return TurnResult{Output: resultJSON(map[string]string{"image_id": id}, nil)}
}

func imageImportReadError(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "image_not_found"
	case errors.Is(err, os.ErrPermission):
		return "image_permission_denied"
	default:
		return "image_unreadable"
	}
}
