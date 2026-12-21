package feishu

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"flashclaw/internal/conversation"
	"flashclaw/internal/inboundfiles"
)

func (in incoming) asyncFile() bool {
	return (in.privateAuthorized || in.group) && in.fileParent == "" && (in.fileBody != nil || in.extended != nil && (in.extended.kind == "audio" || in.extended.kind == "media"))
}
func (in incoming) freezeFile() incoming {
	if in.download != nil && in.fileNote == "" {
		data, _ := json.Marshal(in.download.Reference())
		in.fileNote = "飞书入站文件：" + string(data)
	}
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
func (b bot) fetchDownload(ctx context.Context, scope feishuScope, in incoming) (string, error) {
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
	if len(saved) != 0 {
		if len(saved) != 1 || saved[0].FileRef == nil || scoped.CheckAttachment(ctx, in.id, saved[0].Part) != nil {
			return "", errFileUnavailable
		}
		return filepath.Abs(filepath.Join(root.Name(), filepath.FromSlash(*saved[0].FileRef)))
	}
	var files []stagedFeishuFile
	if in.extended != nil {
		files, err = b.stageExtendedInbound(ctx, in, scoped.Key, scope)
	} else {
		var file stagedFeishuFile
		file, err = b.ingestFile(ctx, in, scoped.Key, scope, 0, nil)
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
	if err = scoped.SaveFeishuDownload(ctx, in.id, files[0].ref); err != nil {
		return "", err
	}
	committed = true
	return path, nil
}
