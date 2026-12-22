package feishu

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"flashclaw/internal/conversation"
	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/storage/sqlite"
)

func (in incoming) asyncFile() bool {
	return (in.privateAuthorized || in.group) && in.fileParent == "" && (in.hasPostFiles() || in.fileBody != nil || in.extended != nil && (in.extended.kind == "audio" || in.extended.kind == "media"))
}

// The part indexes match the native rich post, including synchronous inline images.
// A nil file slot is an image, not an unfinished transfer.
type downloadBatch struct{ parts []*inboundfiles.File }

func (q *inbox) startFiles(scope feishuScope, in incoming) *downloadBatch {
	files := q.filesFor(scope)
	start := func(part int, item incoming) *inboundfiles.File {
		return files.Start(func(ctx context.Context) (string, error) { return q.fetchFile(ctx, scope, item, part) })
	}
	if !in.hasPostFiles() {
		return &downloadBatch{[]*inboundfiles.File{start(0, in)}}
	}
	parts := make([]*inboundfiles.File, len(in.postMedia.isImage))
	file := 0
	for part, image := range in.postMedia.isImage {
		if !image {
			item := in
			item.fileBody = in.postMedia.fileBodies[file]
			parts[part] = start(part, item)
			file++
		}
	}
	return &downloadBatch{parts}
}

func (in incoming) freezeFile() incoming {
	if in.download == nil || in.fileNote != "" {
		return in
	}
	if !in.hasPostFiles() {
		data, _ := json.Marshal(in.download.parts[0].Reference())
		in.fileNote = "飞书入站文件：" + string(data)
		return in
	}
	type part struct {
		inboundfiles.Reference
		Image int `json:"inline_image,omitempty"`
	}
	ordered := make([]part, len(in.download.parts))
	image := 0
	for i, file := range in.download.parts {
		if file == nil {
			image++
			ordered[i].Image = image
		} else {
			ordered[i].Reference = file.Reference()
		}
	}
	data, _ := json.Marshal(ordered)
	in.fileNote = "飞书富文本媒体（按原顺序，inline_image 为正文图片序号）：" + string(data)
	return in
}
func (in incoming) modelText() string {
	if in.fileNote == "" {
		return in.text
	}
	return strings.TrimSpace(in.text + "\n" + in.fileNote)
}

// The map outlives a transient lane so a later turn can query a completed
// transfer. Only admission and lane handoff call these methods, under q.mu.
func (q *inbox) filesFor(scope feishuScope) *inboundfiles.Scope {
	if q.downloads == nil {
		return nil
	}
	if q.downloads[scope] == nil {
		q.downloads[scope] = inboundfiles.New(q.intake)
	}
	return q.downloads[scope]
}
func (q *inbox) stopDownloads(scope feishuScope) {
	if d := q.downloads[scope]; d != nil {
		delete(q.downloads, scope)
		d.Stop()
		q.workers.Go(d.Wait)
	}
}
func (b bot) fetchDownload(ctx context.Context, scope feishuScope, in incoming, part int) (string, error) {
	if !in.asyncFile() || scopeFor(b.cfg, in) != scope {
		return "", errFileUnavailable
	}
	scoped, err := b.storage.Bind(ctx, feishuIdentity(scope), nil, conversation.Key{}, b.model, b.authorizeIdentity, false)
	if err != nil {
		return "", err
	}
	defer scoped.Close()
	b.scoped = scoped
	root, err := scoped.FeishuDataRoot(ctx)
	if err != nil {
		return "", err
	}
	_, saved, err := scoped.MediaBundle(ctx, in.id, "")
	if err != nil {
		return "", err
	}
	for _, existing := range saved {
		if existing.Part != part {
			continue
		}
		if existing.Kind != "document" || existing.FileRef == nil || scoped.CheckAttachment(ctx, in.id, part) != nil {
			return "", errFileUnavailable
		}
		return filepath.Abs(filepath.Join(root.Name(), filepath.FromSlash(*existing.FileRef)))
	}
	var files []stagedFeishuFile
	if in.extended != nil {
		files, err = b.stageExtendedInbound(ctx, in, scoped.Key, scope)
	} else {
		var file stagedFeishuFile
		file, err = b.stageFile(ctx, in, scoped.Key, scope, part, nil, true)
		files = []stagedFeishuFile{file}
	}
	if err != nil {
		return "", err
	}
	committed := false
	defer func() { releaseExtendedFiles(files, committed) }()
	if len(files) != 1 {
		return "", errFileUnavailable
	}
	path, err := filepath.Abs(filepath.Join(root.Name(), filepath.FromSlash(files[0].ref)))
	if err != nil {
		return "", err
	}
	if err = scoped.SaveFeishuMediaPart(ctx, sqlite.MediaPart{MessageKey: in.id, Part: part, Kind: "document", FileRef: &files[0].ref}); err != nil {
		return "", err
	}
	committed = true
	return path, nil
}
