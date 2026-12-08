package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

var (
	errArtifactUnconfirmed = errors.New("artifact delivery was not confirmed by Feishu")
	errArtifactRejected    = errors.New("artifact delivery was rejected by Feishu")
	errArtifactPostFormat  = errors.New("combined post content was rejected by Feishu")
	errArtifactUpload      = errors.New("artifact upload was not acknowledged by Feishu")
	errArtifactImageFormat = errors.New("image representation was rejected by Feishu")
)

type artifactRequestKey struct{}

type artifactUploadReader struct {
	io.Reader
	name string
}

func (r artifactUploadReader) Name() string { return r.name }

func uploadArtifact(ctx context.Context, api *lark.Client, file preparedArtifact) (string, error) {
	if ctx.Err() != nil {
		return "", errArtifactUpload
	}
	ctx = context.WithValue(ctx, artifactRequestKey{}, true)
	original, err := os.Open(file.snapshot)
	if err != nil {
		return "", errArtifactUpload
	}
	defer original.Close()
	data := artifactUploadReader{artifactReader{ctx, original}, file.info.Name()}
	if file.kind == "image" {
		body := larkim.NewCreateImageReqBodyBuilder().ImageType("message").Image(data).Build()
		resp, err := api.Im.Image.Create(ctx, larkim.NewCreateImageReqBuilder().Body(body).Build())
		if err == nil && resp != nil && resp.ApiResp != nil && resp.StatusCode == http.StatusOK && resp.Success() &&
			resp.Data != nil && imageKeyPattern.MatchString(value(resp.Data.ImageKey)) {
			return value(resp.Data.ImageKey), nil
		}
		if err == nil && resp != nil && resp.ApiResp != nil && resp.StatusCode == http.StatusBadRequest &&
			(resp.Data == nil || value(resp.Data.ImageKey) == "") {
			// Upload Image documents HTTP 400 for image size, format, and resolution:
			// https://open.feishu.cn/document/server-docs/im-v1/image/create.md
			switch resp.Code {
			case 234006, 234011, 234039:
				return "", errArtifactImageFormat
			}
		}
	} else {
		body := larkim.NewCreateFileReqBodyBuilder().FileType("stream").FileName(file.info.Name()).File(data).Build()
		resp, err := api.Im.File.Create(ctx, larkim.NewCreateFileReqBuilder().Body(body).Build())
		if err == nil && resp != nil && resp.ApiResp != nil && resp.StatusCode == http.StatusOK && resp.Success() &&
			resp.Data != nil && fileKeyPattern.MatchString(value(resp.Data.FileKey)) {
			return value(resp.Data.FileKey), nil
		}
	}
	return "", errArtifactUpload
}

func combinedArtifactPost(text string, files []preparedArtifact) string {
	nodes := make([]map[string]string, 0, len(files))
	for _, file := range files {
		nodes = append(nodes, map[string]string{"tag": "img", "image_key": file.key})
	}
	return appendArtifactPostRows(richText(text), nodes)
}

func appendArtifactPostRows(content string, nodes []map[string]string) string {
	var post map[string]struct {
		Content [][]json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal([]byte(content), &post); err != nil {
		return ""
	}
	locale := post["zh_cn"]
	for _, fields := range nodes {
		node, _ := json.Marshal(fields)
		locale.Content = append(locale.Content, []json.RawMessage{node})
	}
	post["zh_cn"] = locale
	encoded, _ := json.Marshal(post)
	return string(encoded)
}

func (b bot) deliverArtifacts(ctx context.Context, in incoming, reply string, turn *artifactTurn, authorize func() bool) error {
	if !authorize() {
		return errArtifactRejected
	}
	ctx = context.WithValue(ctx, artifactRequestKey{}, true)
	dir, err := os.MkdirTemp("", "flashclaw-feishu-artifacts-")
	if err != nil {
		return b.reply(ctx, in, richText(appendArtifactNotice(reply, "无法预检原件，整批附件均未发送。")))
	}
	defer os.RemoveAll(dir)
	files, valid := turn.prepare(ctx, dir)
	if !authorize() {
		return errArtifactRejected
	}
	if !valid {
		return b.reply(ctx, in, artifactReport(reply, files, "整批附件均未发送。", "附件投递结果"))
	}
	if err := turn.claimDelivery(); err != nil {
		notice := "无法登记附件投递，整批附件均未发送。"
		if errors.Is(err, fs.ErrExist) {
			notice = "这条消息已登记过附件投递尝试。请先检查原聊天中的送达情况。"
		}
		return b.reply(ctx, in, richText(appendArtifactNotice(reply, notice)))
	}
	key := in.id + in.replyUUIDSuffix
	allImages := true
	for _, file := range files {
		allImages = allImages && file.kind == "image"
	}
	report := func() error {
		if !authorize() {
			return errArtifactRejected
		}
		return createPost(ctx, b.artifactAPI, in.chat, key+"\x00artifact_status", artifactReport("附件投递结果", files))
	}
	upload := func(i int) bool {
		if !authorize() {
			return false
		}
		file := &files[i]
		uploadedKey, err := uploadArtifact(ctx, b.artifactAPI, *file)
		if errors.Is(err, errArtifactImageFormat) && authorize() {
			file.kind = "file"
			uploadedKey, err = uploadArtifact(ctx, b.artifactAPI, *file)
		}
		if err != nil {
			file.status = "未发送（上传未获确认）"
			return false
		}
		file.key = uploadedKey
		return true
	}
	if allImages {
		for i := range files {
			if !upload(i) {
				if authorize() && strings.TrimSpace(reply) != "" {
					_ = b.reply(ctx, in, richText(reply))
				}
				return report()
			}
			allImages = allImages && files[i].kind == "image"
		}
	}
	if allImages {
		content := combinedArtifactPost(reply, files)
		if !authorize() {
			return errArtifactRejected
		}
		if content == "" {
			return report()
		}
		received, err := publishArtifact(ctx, b.artifactAPI, in.chat, key+"\x00artifact_post", "post", content)
		if !errors.Is(err, errArtifactPostFormat) {
			acknowledged := artifactImageReceipts(received)
			expected := make(map[string]int)
			for _, file := range files {
				expected[file.key]++
			}
			allConfirmed := err == nil
			for i := range files {
				file := &files[i]
				switch {
				case err != nil:
					file.status = artifactSendStatus(err)
				case acknowledged[file.key] >= expected[file.key]:
					file.status = artifactSendStatus(nil)
				default:
					allConfirmed = false
					file.status = artifactSendStatus(errArtifactUnconfirmed)
				}
			}
			if !allConfirmed {
				return report()
			}
			return nil
		}
	}
	if !authorize() {
		return errArtifactRejected
	}
	if strings.TrimSpace(reply) != "" {
		if err := b.reply(ctx, in, richText(reply)); err != nil {
			return errors.Join(err, report())
		}
	}
	for i := range files {
		file := &files[i]
		if !authorize() || (file.key == "" && !upload(i)) || !authorize() {
			return report()
		}
		content, _ := json.Marshal(map[string]string{file.kind + "_key": file.key})
		_, err := publishArtifact(ctx, b.artifactAPI, in.chat, fmt.Sprintf("%s\x00artifact\x00%d", key, i), file.kind, string(content))
		file.status = artifactSendStatus(err)
		if err != nil {
			return report()
		}
	}
	return nil
}

func artifactReport(text string, files []preparedArtifact, notices ...string) string {
	// Status rows are Markdown, but filenames within them are literal text.
	nodes := make([]map[string]string, 0, len(notices)+len(files))
	for _, notice := range notices {
		nodes = append(nodes, map[string]string{"tag": "md", "text": notice})
	}
	for i, file := range files {
		line := fmt.Sprintf("%d. %s：%s", i+1, artifactLiteralFilename(file.name), file.status)
		nodes = append(nodes, map[string]string{"tag": "md", "text": line})
	}
	return appendArtifactPostRows(richText(text), nodes)
}

// Escape both CommonMark formatting and Feishu's extension starters. Keep
// the original filename in the upload itself; this is only display text.
func artifactLiteralFilename(name string) string {
	var text strings.Builder
	for _, r := range name {
		if strings.ContainsRune("\\*_`[]<>&!~|@", r) {
			text.WriteByte('\\')
		}
		text.WriteRune(r)
	}
	return text.String()
}

func artifactSendStatus(err error) string {
	switch err {
	case nil:
		return "已送达"
	case errArtifactRejected:
		return "未发送（飞书拒绝）"
	default:
		return "送达结果不明，请先检查原聊天"
	}
}

func publishArtifact(ctx context.Context, api *lark.Client, chat, uuidKey, kind, content string) (string, error) {
	if ctx.Err() != nil {
		return "", errArtifactRejected
	}
	resp, err := requestMessage(context.WithValue(ctx, artifactRequestKey{}, true), api, chat, uuidKey, kind, content)
	if err != nil || resp == nil || resp.ApiResp == nil {
		return "", errArtifactUnconfirmed
	}
	noReceipt := resp.Data == nil || value(resp.Data.MessageId) == ""
	rejection := noReceipt && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests)
	if rejection && kind == "post" {
		if resp.Code == 230025 {
			return "", errArtifactPostFormat
		}
		if resp.Code == 230001 {
			// 230001 also covers invalid receivers and other parameters. Only a
			// content-specific rejection licenses sending a different representation.
			switch strings.ToLower(strings.TrimSpace(resp.Msg)) {
			case "invalid post content", "your request contains an invalid request parameter, ext=invalid post content":
				return "", errArtifactPostFormat
			}
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Success() &&
		resp.Data != nil && messageID.MatchString(value(resp.Data.MessageId)) &&
		value(resp.Data.ChatId) == chat && value(resp.Data.MsgType) == kind &&
		resp.Data.Body != nil {
		received := value(resp.Data.Body.Content)
		if kind == "post" || matchesArtifactKey(kind, content, received) {
			return received, nil
		}
	}
	if rejection {
		switch resp.Code {
		case 230001, 230002, 230006, 230013, 230017, 230018, 230020, 230022, 230025, 230027,
			230028, 230029, 230034, 230035, 230053, 230054, 230055, 232009, 99991672:
			return "", errArtifactRejected
		}
	}
	return "", errArtifactUnconfirmed
}

func matchesArtifactKey(kind, sent, received string) bool {
	var want, got map[string]string
	key := kind + "_key"
	return json.Unmarshal([]byte(sent), &want) == nil && json.Unmarshal([]byte(received), &got) == nil &&
		want[key] != "" && want[key] == got[key]
}

// Feishu can reserialize post content. Count confirmed native image nodes
// independently so a partial receipt preserves known delivery.
func artifactImageReceipts(received string) map[string]int {
	type locale struct {
		Content [][]struct {
			Tag string `json:"tag"`
			Key string `json:"image_key"`
		} `json:"content"`
	}
	var got locale
	if json.Unmarshal([]byte(received), &got) != nil {
		return nil
	}
	if got.Content == nil {
		var localized map[string]locale
		if json.Unmarshal([]byte(received), &localized) != nil {
			return nil
		}
		got = localized["zh_cn"]
	}
	keys := make(map[string]int)
	for _, row := range got.Content {
		for _, node := range row {
			if node.Tag == "img" && node.Key != "" {
				keys[node.Key]++
			}
		}
	}
	return keys
}
