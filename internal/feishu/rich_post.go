package feishu

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/config"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

const (
	maxPostMedia          = 10
	postMediaLimitNotice  = "这条富文本的附件太多。请分批发送，每条最多 10 个媒体项。"
	unsupportedPostNotice = "这条富文本含有暂时无法读取的附件或内容。请将媒体分开发送，或补充文字说明。"
	unsupportedPostPart   = "[此富文本的部分内容无法读取]"
)

type postMediaBatch struct {
	imageKeys  []string
	fileBodies []*string
	isImage    []bool // order of top-level media nodes
}

type richPostNode struct {
	Tag    string `json:"tag"`
	Text   string `json:"text"`
	UserID string `json:"user_id"`
	// Keep malformed keys distinguishable from a malformed post body.
	ImageKey jsontext.Value `json:"image_key"`
	FileKey  jsontext.Value `json:"file_key"`
	FileName jsontext.Value `json:"file_name"`
}

func classifyRichPost(cfg config.Feishu, msg *larkim.EventMessage, in incoming) incoming {
	in.group = value(msg.ChatType) == "group"
	if cfg.Validate() != nil || (!in.privateAuthorized && (!in.group || !slices.Contains(cfg.GroupChatIDs, in.chat))) {
		return incoming{}
	}
	raw := value(msg.Content)
	var body struct {
		Title   string           `json:"title"`
		Content [][]richPostNode `json:"content"`
	}
	// Ignore display metadata without accepting duplicate object keys or
	// looking for resource keys or mentions inside arbitrary nested fields.
	if len(raw) > maxMessageBody || json.Unmarshal([]byte(raw), &body) != nil {
		return incoming{}
	}
	mentions, ok := messageMentions(msg.Mentions)
	if !ok {
		return incoming{}
	}
	mentioned, unsupported := false, false
	var media postMediaBatch
	ownText := strings.TrimSpace(body.Title) != ""
	lines := []string{body.Title}
	for _, paragraph := range body.Content {
		var line strings.Builder
		for _, node := range paragraph {
			switch node.Tag {
			case "at":
				key := node.UserID
				if key != "" && mentionToken.FindString(key) == key && mentions[key].isBot(cfg.BotOpenID) {
					mentioned = true
				}
			case "img":
				var key string
				if json.Unmarshal(node.ImageKey, &key) != nil || !imageKeyPattern.MatchString(key) {
					key = ""
				}
				if len(media.isImage) <= maxPostMedia {
					media.imageKeys = append(media.imageKeys, key)
					media.isImage = append(media.isImage, true)
				}
			case "media":
				if len(media.isImage) <= maxPostMedia {
					media.fileBodies = append(media.fileBodies, richPostFileBody(node))
					media.isImage = append(media.isImage, false)
				}
			case "text", "a", "md":
				// A code fence or blockquote in a markdown node is material,
				// not itself a delivery request.
				if node.Tag == "text" && strings.TrimSpace(node.Text) != "" || node.Tag == "md" && hasPostRequestText(node.Text) {
					ownText = true
				}
				line.WriteString(node.Text)
			case "":
			default:
				unsupported = true
			}
		}
		lines = append(lines, line.String())
	}
	if in.group && !mentioned && !slices.Contains(cfg.GroupNoMentionChatIDs, in.chat) {
		return incoming{}
	}
	in.text = strings.TrimSpace(strings.Join(lines, "\n"))
	if len(media.isImage) > maxPostMedia {
		in.postNotice = postMediaLimitNotice
		return in
	}
	if len(media.isImage) != 0 {
		in.postMedia = &media
		in.image = len(media.imageKeys) != 0
	}
	if unsupported {
		if in.text == "" && !in.image && !in.hasFileCandidate() {
			in.postNotice = unsupportedPostNotice
		} else if in.text == "" {
			in.text = unsupportedPostPart
		} else {
			in.text += "\n\n" + unsupportedPostPart
		}
	}
	if (in.text == "" && !in.image && !in.hasFileCandidate() && in.postNotice == "") || !withinTextLimit(in.text) {
		return incoming{}
	}
	original := in.text
	in.quoteText()
	in.artifactText = ownText && in.text == original
	if !withinTextLimit(in.text) {
		return incoming{}
	}
	if !in.image && !in.hasFileCandidate() && in.postNotice == "" {
		if parent := value(msg.ParentId); messageID.MatchString(parent) {
			in.nativeReplyID = parent
		}
	}
	return in
}

func hasPostRequestText(markdown string) bool {
	var fence byte
	var fenceWidth int
	for line := range strings.SplitSeq(markdown, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[0]
			width := len(trimmed) - len(strings.TrimLeft(trimmed, string(marker)))
			if fence == 0 {
				fence, fenceWidth = marker, width
			} else if fence == marker && width >= fenceWidth && width == len(trimmed) {
				fence = 0
			}
			continue
		}
		if fence == 0 && trimmed != "" && !strings.HasPrefix(trimmed, ">") && !strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "\t") {
			return true
		}
	}
	return false
}

func richPostFileBody(node richPostNode) *string {
	var key, name string
	if json.Unmarshal(node.FileKey, &key) != nil {
		key = ""
	}
	if len(node.FileName) == 0 {
		name = "feishu-media.bin"
	} else if json.Unmarshal(node.FileName, &name) != nil {
		name = ""
	}
	body, _ := json.Marshal(struct {
		Key  string `json:"file_key"`
		Name string `json:"file_name"`
	}{key, name})
	return new(string(body))
}

// Keep post parts distinct in the shared timestamp directory without exposing
// native IDs or requiring a different inbound reference layout.
func postFileStoredName(scope feishuScope, message string, part int, name string) string {
	identity := fmt.Sprintf("%s/%s/%s/%s/%s/%d", scope.AppID, scope.UserOpenID, scope.ChatKind, scope.ChatID, message, part)
	digest := sha256.Sum256([]byte(identity))
	suffix := fmt.Sprintf("-%x", digest[:16])
	ext := filepath.Ext(name)
	candidate := strings.TrimSuffix(name, ext) + suffix + ext
	if tools.ValidFeishuInboundName(candidate) {
		return candidate
	}
	// Adding the suffix can put an otherwise valid name over the length limit.
	candidate = "feishu-media" + suffix + ext
	if tools.ValidFeishuInboundName(candidate) {
		return candidate
	}
	return "feishu-media" + suffix + ".bin"
}

func (m *postMediaBatch) parts(message string, files []stagedFeishuFile, images []string) []sqlite.MediaPart {
	parts := make([]sqlite.MediaPart, 0, len(m.isImage))
	for i, isImage := range m.isImage {
		part := sqlite.MediaPart{MessageKey: message, Part: i}
		if isImage {
			part.Kind, part.ImageID = "image", &images[0]
			images = images[1:]
		} else {
			part.Kind, part.FileRef = "document", &files[0].ref
			files = files[1:]
		}
		parts = append(parts, part)
	}
	return parts
}
