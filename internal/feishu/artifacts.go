package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"flashclaw/internal/artifact"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/tools"
)

const (
	maxArtifactImage            = 10_000_000
	maxArtifactFile             = 30_000_000
	artifactDirectory           = ".feishu-artifacts"
	artifactAuthorizationNotice = "附件未发送。请在当前飞书聊天中直接发起交付请求。"
)

type artifactTurn struct {
	workspace, scopeHash string
	dataRoot             *os.Root
	direct               bool
	sources              []string
	files                []artifact.Directive
}

func newArtifactTurn(workspace string, dataRoot *os.Root, scope feishuScope, in incoming) *artifactTurn {
	hash := sha256.Sum256([]byte(strings.Join([]string{scope.AppID, scope.UserOpenID, scope.ChatKind, scope.ChatID}, "\x00")))
	turn := &artifactTurn{workspace: workspace, dataRoot: dataRoot, scopeHash: hex.EncodeToString(hash[:]), direct: true}
	turn.observe(in)
	return turn
}

func (turn *artifactTurn) observe(in incoming) {
	turn.direct = turn.direct && in.artifactText && !in.image && !in.hasFileCandidate() &&
		in.questionClick == nil && in.questionContext == ""
	if turn.direct {
		digest := sha256.Sum256([]byte(in.id))
		turn.sources = append(turn.sources, ".attempt-"+hex.EncodeToString(digest[:]))
	}
}

// claimDelivery commits all source IDs in one rename before any network send.
// An interrupted staging directory is ignored on replay.
func (turn *artifactTurn) claimDelivery() error {
	if len(turn.sources) == 0 {
		return errArtifactRejected
	}
	base, err := os.OpenRoot(turn.workspace)
	if err != nil {
		return err
	}
	defer base.Close()
	artifacts, err := tools.OpenArtifactStateDirectory(base, artifactDirectory, true)
	if err != nil {
		return err
	}
	defer artifacts.Close()
	root, err := tools.OpenArtifactStateDirectory(artifacts, turn.scopeHash, true)
	if err != nil {
		return err
	}
	defer root.Close()

	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	for _, source := range turn.sources {
		if _, err := root.Lstat(source); !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				return fs.ErrExist
			}
			return err
		}
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".batch-") {
			continue
		}
		if err := checkArtifactBatch(root, entry.Name(), turn.sources); err != nil {
			return err
		}
	}
	stage := ".pending-" + generatedid.New(generatedid.Turn)
	if err := root.Mkdir(stage, 0o700); err != nil {
		return err
	}
	defer root.RemoveAll(stage)
	for _, source := range turn.sources {
		if err := root.Mkdir(stage+"/"+source, 0o700); err != nil {
			return err
		}
	}
	staged, err := root.Open(stage)
	if err != nil {
		return err
	}
	err = staged.Sync()
	_ = staged.Close()
	if err != nil {
		return err
	}
	batch := ".batch-" + strings.TrimPrefix(turn.sources[0], ".attempt-")
	if _, err := root.Lstat(batch); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return fs.ErrExist
		}
		return err
	}
	if err := root.Rename(stage, batch); err != nil {
		return err
	}
	return dir.Sync()
}

func checkArtifactBatch(root *os.Root, batch string, sources []string) error {
	child, err := tools.OpenArtifactStateDirectory(root, batch, false)
	if err != nil {
		return err
	}
	defer child.Close()
	for _, source := range sources {
		if _, err := child.Lstat(source); !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				return fs.ErrExist
			}
			return err
		}
	}
	return nil
}

func stripArtifactDirectives(reply string) string {
	body, _, _ := artifact.Trailer(reply, 0)
	return body
}

func (turn *artifactTurn) filter(reply string) string {
	body, directives, invalid := artifact.Trailer(reply, 0)
	turn.files = nil
	switch {
	case len(directives) == 0 && !invalid:
		return body
	case !turn.direct:
		return appendArtifactNotice(body, artifactAuthorizationNotice)
	case invalid:
		return appendArtifactNotice(body, "附件指令无效，整批附件均未发送。")
	default:
		turn.files = directives
	}
	return body
}

func appendArtifactNotice(body, notice string) string {
	if strings.TrimSpace(body) == "" {
		return notice
	}
	return body + "\n\n" + notice
}

type preparedArtifact struct {
	name, kind, key, status string
	info                    os.FileInfo
	snapshot                string
}

func (turn *artifactTurn) prepare(ctx context.Context, dir string) ([]preparedArtifact, bool) {
	files := make([]preparedArtifact, len(turn.files))
	valid := true
	for i, directive := range turn.files {
		file := &files[i]
		file.name = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return '�'
			}
			return r
		}, path.Base(directive.Path))
		file.status = "未尝试发送"
		file.snapshot = filepath.Join(dir, fmt.Sprint(i))
		if err := turn.snapshot(ctx, directive, file); err != nil {
			file.status = "预检失败（" + err.Error() + "）"
			valid = false
			continue
		}
		for _, prior := range files[:i] {
			if prior.info != nil && os.SameFile(prior.info, file.info) {
				file.status = "预检失败（重复文件）"
				valid = false
				break
			}
		}
	}
	return files, valid
}

func (turn *artifactTurn) snapshot(ctx context.Context, directive artifact.Directive, file *preparedArtifact) error {
	if ctx.Err() != nil {
		return errors.New("预检已取消")
	}
	if strings.ContainsFunc(path.Base(directive.Path), func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
		return errors.New("文件名含有不安全字符")
	}
	original, info, err := turn.openOriginal(directive.Path)
	if errors.Is(err, tools.ErrOutboundOriginalTooLarge) {
		return errors.New("超过 30 MB 文件上限")
	}
	if err != nil {
		// The shared opener may return a filesystem error. Keep it out of messages and logs.
		return errors.New("文件缺失、不安全或为空")
	}
	defer original.Close()
	snapshot, err := os.OpenFile(file.snapshot, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return errors.New("无法暂存原件供发送")
	}
	defer snapshot.Close()
	n, err := io.Copy(snapshot, io.LimitReader(artifactReader{ctx, original}, maxArtifactFile+1))
	after, statErr := original.Stat()
	if err != nil || statErr != nil || n != info.Size() || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return errors.New("未能完整读取原件")
	}
	file.info, file.kind = info, "file"
	if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
		return errors.New("无法读取待发送的原件")
	}
	extension := strings.ToLower(path.Ext(info.Name()))
	switch extension {
	case ".tif", ".tiff", ".heic":
		// Lark's image endpoint converts TIFF and HEIC to JPG.
		return nil
	}
	if directive.Kind == "document" {
		return nil
	}
	if extension != ".jpg" && extension != ".jpeg" && extension != ".png" {
		if directive.Kind == "photo" {
			return errors.New("原生图片须为 JPEG 或 PNG")
		}
		return nil
	}
	config, format, err := image.DecodeConfig(artifactReader{ctx, snapshot})
	if err != nil || (extension == ".png" && format != "png") || (extension != ".png" && format != "jpeg") {
		return errors.New("图片内容与 JPEG 或 PNG 扩展名不匹配")
	}
	// Bound full decoding even for a compressed image with a huge pixel count.
	// Images outside the native envelope remain eligible as original files.
	if n > maxArtifactImage || config.Width > 12000 || config.Height > 12000 || int64(config.Width)*int64(config.Height) > 16_000_000 {
		return nil
	}
	if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
		return errors.New("无法读取待发送的图片")
	}
	if _, _, err := image.Decode(artifactReader{ctx, snapshot}); err != nil {
		return errors.New("图片内容不完整或无法解码")
	}
	file.kind = "image"
	return nil
}

func (turn *artifactTurn) openOriginal(name string) (*os.File, os.FileInfo, error) {
	if strings.HasPrefix(name, "media/outbound/") {
		if turn.dataRoot == nil {
			return nil, nil, errors.New("attachment data root unavailable")
		}
		return tools.OpenOutboundOriginalAt(turn.dataRoot, name, maxArtifactFile)
	}
	return tools.OpenOutboundOriginal(turn.workspace, name, maxArtifactFile)
}

type artifactReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r artifactReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
