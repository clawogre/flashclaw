package feishu

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/artifact"
	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

type artifactFixtureCall struct {
	kind, content, uuid string
}

type artifactFixture struct {
	calls              []artifactFixtureCall
	uploadSizes        []int64
	uploadNames        []string
	fileNames          []string
	uploadBytes        *bytes.Buffer
	answer             func(kind, content string) (int, string, error)
	allowLiteralMarker bool
}

func (f *artifactFixture) client(t *testing.T, chat string) *lark.Client {
	encodedMarker, err := json.Marshal(artifact.Marker)
	require.NoError(t, err)
	markerInJSON := strings.Trim(string(encodedMarker), `"`)
	return lark.NewClient("cli_artifactfixture", "synthetic",
		lark.WithOpenBaseUrl("https://artifact.example.invalid"), lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "artifact.example.invalid", req.URL.Host)
			status, body := http.StatusOK, ""
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				body = `{"code":0,"tenant_access_token":"synthetic","expire":7200}`
			case "/open-apis/im/v1/files", "/open-apis/im/v1/images":
				kind := "file"
				if strings.HasSuffix(req.URL.Path, "/images") {
					kind = "image"
				}
				f.calls = append(f.calls, artifactFixtureCall{kind: "upload_" + kind})
				_, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
				if !assert.NoError(t, err) {
					return nil, err
				}
				parts := multipart.NewReader(req.Body, params["boundary"])
				for {
					part, err := parts.NextPart()
					if err == io.EOF {
						break
					}
					if !assert.NoError(t, err) {
						return nil, err
					}
					if part.FormName() == kind {
						dest := io.Discard
						if f.uploadBytes != nil {
							dest = f.uploadBytes
						}
						n, err := io.Copy(dest, part)
						assert.NoError(t, err)
						f.uploadSizes = append(f.uploadSizes, n)
						f.uploadNames = append(f.uploadNames, part.FileName())
					}
					if part.FormName() == "file_name" {
						name, err := io.ReadAll(part)
						assert.NoError(t, err)
						f.fileNames = append(f.fileNames, string(name))
					}
				}
				body = fmt.Sprintf(`{"code":0,"data":{"%s_key":"%s_fixture_%d"}}`, kind, kind, len(f.uploadSizes))
			case "/open-apis/im/v1/messages":
				assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
				var message map[string]string
				if err := json.NewDecoder(req.Body).Decode(&message); !assert.NoError(t, err) {
					return nil, err
				}
				assert.Equal(t, chat, message["receive_id"])
				assert.Len(t, message["uuid"], 32)
				kind, content := message["msg_type"], message["content"]
				if !f.allowLiteralMarker {
					assert.NotContains(t, content, artifact.Marker)
					assert.NotContains(t, content, markerInJSON)
				}
				f.calls = append(f.calls, artifactFixtureCall{kind: kind, content: content, uuid: message["uuid"]})
				body = fmt.Sprintf(`{"code":0,"data":{"message_id":"om_sent%d","chat_id":%q,"msg_type":%q,"body":{"content":%q}}}`,
					len(f.calls), chat, kind, content)
			default:
				return nil, fmt.Errorf("unexpected fixture route %q", req.URL.Path)
			}
			if f.answer != nil && len(f.calls) != 0 {
				last := f.calls[len(f.calls)-1]
				if override, replacement, err := f.answer(last.kind, last.content); err != nil || override != 0 {
					if err != nil {
						return nil, err
					}
					status, body = override, replacement
				}
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})))
}

func (f *artifactFixture) kinds() []string {
	var result []string
	for _, call := range f.calls {
		result = append(result, call.kind)
	}
	return result
}

func fixtureArtifactTurn(t *testing.T, workspace string, in incoming) (*artifactTurn, string) {
	t.Helper()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "work"), 0o700))
	return newArtifactTurn(workspace, nil, scopeFor(fixtureConfig, in), in), "work"
}

func fixtureArtifactPDF(t *testing.T, workspace, name string, size int64) {
	t.Helper()
	file, err := os.Create(filepath.Join(workspace, name))
	require.NoError(t, err)
	_, err = io.WriteString(file, "%PDF-1.7\n% fixture\n")
	require.NoError(t, err)
	require.NoError(t, file.Truncate(size))
	require.NoError(t, file.Close())
}

func fixtureArtifactPNG(t *testing.T, workspace, name string, size int) {
	t.Helper()
	var small bytes.Buffer
	require.NoError(t, png.Encode(&small, image.NewNRGBA(image.Rect(0, 0, 2, 2))))
	if size == 0 {
		require.NoError(t, os.WriteFile(filepath.Join(workspace, name), small.Bytes(), 0o600))
		return
	}
	file, err := os.Create(filepath.Join(workspace, name))
	require.NoError(t, err)
	contents := small.Bytes()
	// Insert valid ancillary padding before IEND without allocating the fixture size.
	_, err = file.Write(contents[:len(contents)-12])
	require.NoError(t, err)
	padding := size - len(contents) - 12
	require.NoError(t, binary.Write(file, binary.BigEndian, uint32(padding)))
	checksum := crc32.NewIEEE()
	_, err = io.WriteString(io.MultiWriter(file, checksum), "paDd")
	require.NoError(t, err)
	var zero [32 << 10]byte
	for remaining := padding; remaining > 0; {
		n := min(remaining, len(zero))
		_, err := checksum.Write(zero[:n])
		require.NoError(t, err)
		remaining -= n
	}
	_, err = file.Seek(int64(padding), io.SeekCurrent)
	require.NoError(t, err)
	require.NoError(t, binary.Write(file, binary.BigEndian, checksum.Sum32()))
	_, err = file.Write(contents[len(contents)-12:])
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

func artifactFinal(kind, name string) string {
	return artifactFinalText("**Fixture result**", kind, name)
}

func artifactFinalText(text, kind, name string) string {
	return fmt.Sprintf("%s\n\n%s {\"kind\":%q,\"path\":%q} -->", text, artifact.Marker, kind, name)
}

func TestFeishuArtifactOriginalFormatsUseFileUpload(t *testing.T) {
	// A little-endian, uncompressed 1x1 grayscale TIFF with an 8-bit pixel.
	tiff, err := hex.DecodeString("49492a00080000000900000103000100000001000000010103000100000001000000" +
		"02010300010000000800000003010300010000000100000006010300010000000100000011010400010000007a000000" +
		"1501030001000000010000001601040001000000010000001701040001000000010000000000000080")
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"plot.tif", tiff},
		{"plot.tiff", tiff},
		{"plot.HEIC", []byte("synthetic opaque payload for extension-based routing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "生成原件"}
			turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
			ref := dir + "/" + tc.name
			require.NoError(t, os.WriteFile(filepath.Join(turn.workspace, ref), tc.data, 0o600))
			reply := turn.filter(artifactFinal("photo", ref))
			fixture := &artifactFixture{uploadBytes: new(bytes.Buffer)}
			api := fixture.client(t, in.chat)
			b := bot{artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			}}

			require.NoError(t, b.deliverArtifacts(t.Context(), in, reply, turn, func() bool { return true }))
			assert.Equal(t, []string{"post", "upload_file", "file"}, fixture.kinds())
			assert.Equal(t, tc.data, fixture.uploadBytes.Bytes())
			assert.Equal(t, []string{tc.name}, fixture.uploadNames)
		})
	}
}

func TestFeishuArtifactImageTypeMismatchStopsDelivery(t *testing.T) {
	for _, name := range []string{"plot.jpg", "plot.jpeg", "plot.png"} {
		t.Run(name, func(t *testing.T) {
			in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "生成原件"}
			turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
			ref := dir + "/" + name
			if name == "plot.png" {
				var data bytes.Buffer
				require.NoError(t, jpeg.Encode(&data, image.NewGray(image.Rect(0, 0, 2, 2)), nil))
				require.NoError(t, os.WriteFile(filepath.Join(turn.workspace, ref), data.Bytes(), 0o600))
			} else {
				fixtureArtifactPNG(t, turn.workspace, ref, 0)
			}
			reply := turn.filter(artifactFinal("photo", ref))
			fixture := new(artifactFixture)
			api := fixture.client(t, in.chat)
			b := bot{artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			}}

			require.NoError(t, b.deliverArtifacts(t.Context(), in, reply, turn, func() bool { return true }))
			require.Equal(t, []string{"post"}, fixture.kinds())
			assert.Contains(t, fixture.calls[0].content, "图片内容与 JPEG 或 PNG 扩展名不匹配")
		})
	}
}

func TestFeishuArtifactBatches(t *testing.T) {
	const literalName = `**one** ![x](img_v3_fixture) <at user_id="all"> &amp;.pdf`
	const escapedName = `\*\*one\*\* \!\[x\](img\_v3\_fixture) \<at user\_id="all"\> \&amp;.pdf`
	for _, tc := range []struct {
		name                                  string
		names                                 []string
		sizes                                 []int64
		rejectUpload, rejectSend, timeoutSend int
		deny                                  bool
		rekeyCode                             string
		kinds                                 []string
		report                                []string
	}{
		{name: "large original PNG and PDF", names: []string{"plot.png", "report.pdf"}, sizes: []int64{12_000_000, 20_000_000},
			kinds: []string{"post", "upload_file", "file", "upload_file", "file"}},
		{name: "four documents", names: []string{"one.pdf", "two.pdf", "three.pdf", "four.pdf"}, sizes: []int64{1_000_000, 1_000_000, 1_000_000, 1_000_000},
			kinds: []string{"post", "upload_file", "file", "upload_file", "file", "upload_file", "file", "upload_file", "file"}},
		{name: "three files with reallocated receipt keys", names: []string{"one.pdf", "two.pdf", "three.pdf"}, sizes: []int64{1024, 1024, 1024}, rekeyCode: "0",
			kinds: []string{"post", "upload_file", "file", "upload_file", "file", "upload_file", "file"}},
		{name: "reallocated receipt without a success code stops the batch", names: []string{"one.pdf", "two.pdf", "three.pdf"}, sizes: []int64{1024, 1024, 1024}, rekeyCode: "absent",
			kinds: []string{"post", "upload_file", "file", "upload_file", "file", "post"}, report: []string{"1. one.pdf：已送达", "2. two.pdf：送达结果不明，请先检查原聊天", "3. three.pdf：未尝试发送"}},
		{name: "reallocated receipt with null code stops the batch", names: []string{"one.pdf", "two.pdf", "three.pdf"}, sizes: []int64{1024, 1024, 1024}, rekeyCode: "null",
			kinds: []string{"post", "upload_file", "file", "upload_file", "file", "post"}, report: []string{"1. one.pdf：已送达", "2. two.pdf：送达结果不明，请先检查原聊天", "3. three.pdf：未尝试发送"}},
		{name: "whole batch fails preflight", names: []string{"one.png", literalName, "large.pdf", "last.pdf"}, sizes: []int64{0, 0, 40_000_000, 1024},
			kinds: []string{"post"}, report: []string{"整批附件均未发送。", "附件投递结果", "1. one.png：未尝试发送", "2. " + escapedName + "：预检失败（无法打开普通文件）", "3. large.pdf：预检失败（超过 30 MB 文件上限）", "4. last.pdf：未尝试发送"}},
		{name: "permission denies upload midway", names: []string{literalName, "two.pdf", "three.pdf"}, sizes: []int64{1024, 1024, 1024}, rejectUpload: 2,
			kinds: []string{"post", "upload_file", "file", "upload_file", "post"}, report: []string{"1. " + escapedName + "：已送达", "2. two.pdf：未发送（上传未获确认）", "3. three.pdf：未尝试发送"}},
		{name: "bot removed from group midway", names: []string{"one.pdf", "two.pdf", "three.pdf"}, sizes: []int64{1024, 1024, 1024}, rejectSend: 2,
			kinds: []string{"post", "upload_file", "file", "upload_file", "file", "post"}, report: []string{"1. one.pdf：已送达", "2. two.pdf：未发送（飞书拒绝）", "3. three.pdf：未尝试发送"}},
		{name: "attachment publish times out", names: []string{"one.pdf", "two.pdf", "three.pdf"}, sizes: []int64{1024, 1024, 1024}, timeoutSend: 2,
			kinds: []string{"post", "upload_file", "file", "upload_file", "file", "post"}, report: []string{"1. one.pdf：已送达", "2. two.pdf：送达结果不明，请先检查原聊天", "3. three.pdf：未尝试发送"}},
		{name: "local scope denied", names: []string{"one.pdf"}, sizes: []int64{1024}, deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := incoming{chat: "oc_group", id: "om_fixture", group: true, artifactText: true, text: "生成原件"}
			workspace := t.TempDir()
			turn, dir := fixtureArtifactTurn(t, workspace, in)
			var directives []string
			for i, name := range tc.names {
				ref := dir + "/" + name
				kind := "document"
				if strings.HasSuffix(name, ".png") {
					kind = "photo"
				}
				directives = append(directives, strings.TrimPrefix(artifactFinal(kind, ref), "**Fixture result**\n\n"))
				switch {
				case strings.HasSuffix(name, ".png"):
					fixtureArtifactPNG(t, workspace, ref, int(tc.sizes[i]))
				case tc.sizes[i] > 0:
					fixtureArtifactPDF(t, workspace, ref, tc.sizes[i])
				}
			}
			reply := turn.filter("**Fixture result**\n\n" + strings.Join(directives, "\n"))
			require.Len(t, turn.files, len(tc.names))
			uploads, sends := 0, 0
			fixture := &artifactFixture{answer: func(kind, _ string) (int, string, error) {
				if kind == "upload_file" {
					uploads++
					if uploads == tc.rejectUpload {
						return http.StatusForbidden, `{"code":99991672,"msg":"synthetic permission denial"}`, nil
					}
				}
				if kind == "file" {
					sends++
					if tc.rekeyCode != "" {
						content, err := json.Marshal(map[string]string{"file_key": fmt.Sprintf("file_message_%d", sends), "file_name": tc.names[sends-1]})
						if err != nil {
							return 0, "", err
						}
						code := `"code":0,`
						if sends == 2 {
							switch tc.rekeyCode {
							case "absent":
								code = ""
							case "null":
								code = `"code":null,`
							}
						}
						return http.StatusOK, fmt.Sprintf(`{%s"data":{"message_id":"om_rekey%d","chat_id":%q,"msg_type":"file","body":{"content":%q}}}`,
							code, sends, in.chat, string(content)), nil
					}
					if sends == tc.rejectSend {
						return http.StatusBadRequest, `{"code":230002,"msg":"synthetic route denial"}`, nil
					}
					if sends == tc.timeoutSend {
						return 0, "", context.DeadlineExceeded
					}
				}
				return 0, "", nil
			}}
			api := fixture.client(t, in.chat)
			b := bot{artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			}}
			err := b.deliverArtifacts(t.Context(), in, reply, turn, func() bool { return !tc.deny })
			if tc.deny {
				require.ErrorIs(t, err, errArtifactRejected)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.kinds, fixture.kinds())
			if len(tc.report) == 0 && !tc.deny {
				assert.Equal(t, tc.sizes, fixture.uploadSizes)
			}
			if len(tc.report) != 0 {
				require.NotEmpty(t, fixture.calls)
				call := fixture.calls[len(fixture.calls)-1]
				assert.Equal(t, "post", call.kind)
				var post map[string]struct {
					Content [][]map[string]any `json:"content"`
				}
				require.NoError(t, json.Unmarshal([]byte(call.content), &post))
				rows := post["zh_cn"].Content
				require.Len(t, rows, len(tc.report)+1)
				if len(tc.kinds) == 1 {
					assert.Equal(t, []map[string]any{{"tag": "md", "text": "**Fixture result**"}}, rows[0])
					assert.Equal(t, "422c06c1fc178689dfd433ca89b829d9", call.uuid)
				} else {
					assert.Equal(t, []map[string]any{{"tag": "md", "text": "附件投递结果"}}, rows[0])
					assert.Equal(t, "3e19842f05e049accb26abcd30f2eb13", call.uuid)
				}
				for i, line := range tc.report {
					assert.Equal(t, []map[string]any{{"tag": "md", "text": line}}, rows[i+1])
				}
			}
			for i, name := range tc.names {
				if tc.sizes[i] == 0 {
					continue
				}
				info, err := os.Stat(filepath.Join(workspace, dir, name))
				require.NoError(t, err)
				assert.Equal(t, tc.sizes[i], info.Size())
			}
		})
	}
}

func TestFeishuArtifactImageUploadFallback(t *testing.T) {
	for _, tc := range []struct {
		name, filename, body string
		status               int
		uploadErr            error
		mixed, uncertainSend bool
		kinds                []string
	}{
		{name: "format rejection", filename: "原件 [plot].png", status: 400, body: `{"code":234011}`,
			kinds: []string{"upload_image", "upload_file", "post", "file"}},
		{name: "size rejection", filename: "原件 [plot].jpeg", status: 400, body: `{"code":234006}`,
			kinds: []string{"upload_image", "upload_file", "post", "file"}},
		{name: "resolution rejection alongside native image", filename: "原件 [plot].png", status: 400, body: `{"code":234039}`, mixed: true,
			kinds: []string{"upload_image", "upload_image", "upload_file", "post", "image", "file"}},
		{name: "unconfirmed fallback publish", filename: "原件 [plot].png", status: 400, body: `{"code":234011}`, uncertainSend: true,
			kinds: []string{"upload_image", "upload_file", "post", "file", "post"}},
		{name: "permission denial", filename: "plot.png", status: 403, body: `{"code":99991672}`,
			kinds: []string{"upload_image", "post", "post"}},
		{name: "authentication failure", filename: "plot.png", status: 401, body: `{"code":234002}`,
			kinds: []string{"upload_image", "post", "post"}},
		{name: "generic invalid parameter", filename: "plot.png", status: 400, body: `{"code":234001,"msg":"invalid image format"}`,
			kinds: []string{"upload_image", "post", "post"}},
		{name: "network timeout", filename: "plot.png", uploadErr: context.DeadlineExceeded,
			kinds: []string{"upload_image", "post", "post"}},
		{name: "missing image key", filename: "plot.png", status: 200, body: `{"code":0,"data":{}}`,
			kinds: []string{"upload_image", "post", "post"}},
		{name: "contradictory image key", filename: "plot.png", status: 400, body: `{"code":234011,"data":{"image_key":"image_fixture_1"}}`,
			kinds: []string{"upload_image", "post", "post"}},
		{name: "server failure with representation code", filename: "plot.png", status: 500, body: `{"code":234011}`,
			kinds: []string{"upload_image", "post", "post"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "发原件"}
			turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
			ref := dir + "/" + tc.filename
			var original bytes.Buffer
			picture := image.NewGray(image.Rect(0, 0, 3, 2))
			if strings.HasSuffix(ref, ".jpeg") {
				require.NoError(t, jpeg.Encode(&original, picture, nil))
			} else {
				require.NoError(t, png.Encode(&original, picture))
			}
			originalPath := filepath.Join(turn.workspace, ref)
			require.NoError(t, os.WriteFile(originalPath, original.Bytes(), 0o600))
			final := artifactFinal("photo", ref)
			var expectedUploads bytes.Buffer
			var expectedNames []string
			imageAttempts := 1
			if tc.mixed {
				native := dir + "/native.png"
				fixtureArtifactPNG(t, turn.workspace, native, 0)
				data, err := os.ReadFile(filepath.Join(turn.workspace, native))
				require.NoError(t, err)
				expectedUploads.Write(data)
				expectedNames = append(expectedNames, "native.png")
				imageAttempts++
				final = artifactFinal("photo", native) + strings.TrimPrefix(final, "**Fixture result**\n")
			}
			reply := turn.filter(final)
			require.Len(t, turn.files, imageAttempts)
			fixture := &artifactFixture{uploadBytes: new(bytes.Buffer)}
			imageUploads := 0
			fixture.answer = func(kind, _ string) (int, string, error) {
				if kind == "upload_image" {
					imageUploads++
					if imageUploads == imageAttempts {
						return tc.status, tc.body, tc.uploadErr
					}
				}
				if kind == "file" && tc.uncertainSend {
					return 0, "", context.DeadlineExceeded
				}
				return 0, "", nil
			}
			api := fixture.client(t, in.chat)
			b := bot{artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			}}
			require.NoError(t, b.deliverArtifacts(t.Context(), in, reply, turn, func() bool { return true }))
			require.Equal(t, tc.kinds, fixture.kinds())
			expectedUploads.Write(original.Bytes())
			expectedNames = append(expectedNames, tc.filename)
			if tc.kinds[imageAttempts] == "upload_file" {
				expectedUploads.Write(original.Bytes())
				expectedNames = append(expectedNames, tc.filename)
				assert.Equal(t, []string{tc.filename}, fixture.fileNames)
			}
			assert.Equal(t, expectedUploads.Bytes(), fixture.uploadBytes.Bytes())
			assert.Equal(t, expectedNames, fixture.uploadNames)
			for _, call := range fixture.calls {
				switch call.kind {
				case "post":
					assert.NotContains(t, call.content, `"tag":"img"`)
					assert.NotContains(t, call.content, "file_fixture")
				case "image":
					assert.JSONEq(t, `{"image_key":"image_fixture_1"}`, call.content)
				case "file":
					assert.JSONEq(t, fmt.Sprintf(`{"file_key":"file_fixture_%d"}`, imageAttempts+1), call.content)
				}
			}
			if tc.uncertainSend {
				assert.Contains(t, fixture.calls[len(fixture.calls)-1].content, "送达结果不明")
			}
			after, err := os.ReadFile(originalPath)
			require.NoError(t, err)
			assert.Equal(t, original.Bytes(), after)
		})
	}
}

func TestFeishuCombinedArtifactReceipts(t *testing.T) {
	const markdown = "**Fixture result**\r\n\r\n```text\r\n<ssh://demo@example.invalid>\r\nvalues[i](x)  \r\n```"
	const markdownRow = `[{"tag":"md","text":%q}]`
	const imageRow = `[{"tag":"img","image_key":"image_fixture_1"}]`
	for _, tc := range []struct {
		name, body string
		status     int
		err        error
		kinds      []string
		report     string
		outcome    string
	}{
		{name: "combined acknowledged", kinds: []string{"upload_image", "post"}},
		{name: "confirmed post format only", status: 400, body: `{"code":230001,"msg":"invalid post content"}`,
			kinds: []string{"upload_image", "post", "post", "image"}},
		{name: "documented combined post length rejection", status: 400, body: `{"code":230025}`,
			kinds: []string{"upload_image", "post", "post"}, report: "未发送（飞书拒绝）", outcome: "rejected"},
		{name: "send still in progress is ambiguous", status: 400, body: `{"code":230049}`,
			kinds: []string{"upload_image", "post", "post"}, report: "送达结果不明", outcome: "unconfirmed"},
		{name: "invalid receiver is no format fallback", status: 400, body: `{"code":230001,"msg":"ext=invalid receive_id"}`,
			kinds: []string{"upload_image", "post", "post"}, report: "未发送（飞书拒绝）", outcome: "rejected"},
		{name: "timeout never repeats the post or image", err: context.DeadlineExceeded,
			kinds: []string{"upload_image", "post", "post"}, report: "送达结果不明", outcome: "unconfirmed"},
		{name: "acknowledged text only is ambiguous", status: 200,
			body:  `{"code":0,"data":{"message_id":"om_onlytext","chat_id":"oc_private","msg_type":"post","body":{"content":"{}"}}}`,
			kinds: []string{"upload_image", "post", "post"}, report: "送达结果不明"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "画一张图"}
			turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
			fixtureArtifactPNG(t, turn.workspace, dir+"/plot.png", 0)
			reply := turn.filter(artifactFinalText(markdown, "photo", dir+"/plot.png"))
			require.Equal(t, markdown, reply)
			require.Len(t, turn.files, 1)
			fixture := &artifactFixture{answer: func(kind, content string) (int, string, error) {
				if kind == "post" && strings.Contains(content, "image_fixture") {
					return tc.status, tc.body, tc.err
				}
				return 0, "", nil
			}}
			api := fixture.client(t, in.chat)
			b := bot{artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			}}
			ctx := context.WithValue(t.Context(), finalPostReceiptKey{}, true)
			err := b.deliverArtifacts(ctx, in, reply, turn, func() bool { return true })
			if tc.outcome != "" {
				var failure *turnprogress.ReplyDeliveryError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, tc.outcome, failure.Outcome)
				assert.Equal(t, tc.body, failure.Original)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.kinds, fixture.kinds())
			assert.JSONEq(t, fmt.Sprintf(`{"zh_cn":{"content":[`+markdownRow+`,`+imageRow+`]}}`, markdown), fixture.calls[1].content)
			if tc.kinds[len(tc.kinds)-1] == "image" {
				assert.JSONEq(t, fmt.Sprintf(`{"zh_cn":{"content":[`+markdownRow+`]}}`, markdown), fixture.calls[2].content)
				assert.JSONEq(t, `{"image_key":"image_fixture_1"}`, fixture.calls[3].content)
			}
			if tc.report != "" {
				assert.Contains(t, fixture.calls[len(fixture.calls)-1].content, tc.report)
				assert.NotContains(t, fixture.calls[len(fixture.calls)-1].content, "Fixture result")
			}
		})
	}
}

func TestFeishuPartialCombinedArtifactReceipt(t *testing.T) {
	in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "画两张图"}
	turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
	fixtureArtifactPNG(t, turn.workspace, dir+"/first.png", 0)
	fixtureArtifactPNG(t, turn.workspace, dir+"/second.png", 0)
	final := artifactFinal("photo", dir+"/first.png") + strings.TrimPrefix(artifactFinal("photo", dir+"/second.png"), "**Fixture result**\n")
	reply := turn.filter(final)
	require.Len(t, turn.files, 2)
	fixture := &artifactFixture{answer: func(kind, content string) (int, string, error) {
		if kind == "post" && strings.Contains(content, "image_fixture_2") {
			const received = `{"content":[[{"tag":"img","image_key":"image_fixture_1"}]]}`
			return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"message_id":"om_partial","chat_id":"oc_private","msg_type":"post","body":{"content":%q}}}`, received), nil
		}
		return 0, "", nil
	}}
	api := fixture.client(t, in.chat)
	b := bot{artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
		return sendPost(ctx, api, in, content)
	}}
	require.NoError(t, b.deliverArtifacts(t.Context(), in, reply, turn, func() bool { return true }))
	assert.Equal(t, []string{"upload_image", "upload_image", "post", "post"}, fixture.kinds())
	report := fixture.calls[len(fixture.calls)-1].content
	assert.Contains(t, report, "first.png：已送达")
	assert.Contains(t, report, "second.png：送达结果不明")
}

func TestFeishuArtifactTurnAuthority(t *testing.T) {
	const request = "把 work/report.pdf 发给我"
	const ref = "work/report.pdf"
	const fencedList = "- ```text\n  Synthetic report summary.\n  ```"
	const numberedFence = "1. Prepare\n2. ```go\n   handlers[i](ctx)\n   ```"
	const headingFence = "## Report\n2. ```text\n   Synthetic report summary.\n   ```"
	const lazyFence = "1. Prepare\nthe report\n2. ```text\n   Synthetic report summary.\n   ```"
	const versionFence = "\r\n1. Prepare\r\n2.1 release\r\n2. ```text\r\n   Synthetic report summary.  \r\n   ```"
	const decimalFence = "1. Prepare\n3.14 is the estimate\n2. ```text\n   Synthetic report summary.\n   ```"
	const parenthesizedFence = "1) Prepare\n2.1 release\n2) ```text\n   Synthetic report summary.\n   ```"
	const marker = artifact.Marker + ` {"kind":"document","path":"` + ref + `"} -->`
	const listExample = "- ```markdown\n  " + marker + "\n  ```"
	const numberedExample = "1. Prepare\n2. ```markdown\n   " + marker + "\n   ```"
	const topLevelExample = fencedList + "\n\n```markdown\n\n" + marker + "\n```"
	const changedDelimiterExample = "1. Prepare\n2) ```\n   ```\n\n" + marker
	const changedDelimiterAfterProse = "1. Prepare\nthe report\n2) ```\n   ```\n\n" + marker
	const missingPaddingExample = "1. Prepare\n2.```\n   ```\n\n" + marker
	const versionChangedDelimiter = "1. Prepare\n2.1 release\n2) ```\n   ```\n\n" + marker
	const versionBareFence = "1. Prepare\n2.1 release\n   ```\n   example\n\n" + marker
	const decimalMissingPadding = "1. Prepare\n3.14 is the estimate\n2.```\n   ```\n\n" + marker
	original := []byte("%PDF-1.7\n% original synthetic bytes\n\x00\xff")
	for _, tc := range []struct {
		name, text, modelText, followUp, wantProse                                            string
		generate, absolute, alias, group, quoted, indirectFollowUp, unprocessed, unauthorized bool
		kinds                                                                                 []string
	}{
		{name: "natural language sends the existing original", text: request, kinds: []string{"post", "upload_file", "file"}},
		{name: "intentional trailer after fenced list", text: request, modelText: artifactFinalText(fencedList, "document", ref), wantProse: fencedList, kinds: []string{"post", "upload_file", "file"}},
		{name: "numbered sibling fence with document trailer", text: request, modelText: artifactFinalText(numberedFence, "document", ref), wantProse: numberedFence, kinds: []string{"post", "upload_file", "file"}},
		{name: "ordered fence after ATX heading with document trailer", text: request, modelText: artifactFinalText(headingFence, "document", ref), wantProse: headingFence, kinds: []string{"post", "upload_file", "file"}},
		{name: "ordered sibling after lazy prose with document trailer", text: request, modelText: artifactFinalText(lazyFence, "document", ref), wantProse: lazyFence, kinds: []string{"post", "upload_file", "file"}},
		{name: "ordered sibling after lazy version with document trailer", text: request, modelText: artifactFinalText(versionFence, "document", ref), wantProse: versionFence, kinds: []string{"post", "upload_file", "file"}},
		{name: "ordered sibling after lazy decimal with document trailer", text: request, modelText: artifactFinalText(decimalFence, "document", ref), wantProse: decimalFence, kinds: []string{"post", "upload_file", "file"}},
		{name: "parenthesized sibling after lazy version with document trailer", text: request, modelText: artifactFinalText(parenthesizedFence, "document", ref), wantProse: parenthesizedFence, kinds: []string{"post", "upload_file", "file"}},
		{name: "literal marker in fenced list", text: request, modelText: listExample, wantProse: listExample, kinds: []string{"post"}},
		{name: "literal marker in numbered sibling fence", text: request, modelText: numberedExample, wantProse: numberedExample, kinds: []string{"post"}},
		{name: "literal marker in top-level code after fenced list", text: request, modelText: topLevelExample, wantProse: topLevelExample, kinds: []string{"post"}},
		{name: "changed list delimiter does not authorize delivery", text: request, modelText: changedDelimiterExample, wantProse: changedDelimiterExample, kinds: []string{"post"}},
		{name: "lazy prose does not bridge a changed delimiter for delivery", text: request, modelText: changedDelimiterAfterProse, wantProse: changedDelimiterAfterProse, kinds: []string{"post"}},
		{name: "missing list padding does not authorize delivery", text: request, modelText: missingPaddingExample, wantProse: missingPaddingExample, kinds: []string{"post"}},
		{name: "lazy version does not bridge a changed delimiter", text: request, modelText: versionChangedDelimiter, wantProse: versionChangedDelimiter, kinds: []string{"post"}},
		{name: "bare fence after lazy version keeps trailer literal", text: request, modelText: versionBareFence, wantProse: versionBareFence, kinds: []string{"post"}},
		{name: "lazy decimal does not excuse missing list padding", text: request, modelText: decimalMissingPadding, wantProse: decimalMissingPadding, kinds: []string{"post"}},
		{name: "trailer after version fence still needs a blank line", text: request, modelText: versionFence + "\n" + marker, wantProse: versionFence + "\n\n附件指令无效，整批附件均未发送。", kinds: []string{"post"}},
		{name: "absolute original in authorized group", text: "把指定的绝对路径原件发到这个群", absolute: true, group: true, kinds: []string{"post", "upload_file", "file"}},
		{name: "logical outbound alias uses separate data root", text: "把 media/outbound/report.pdf 发给我", alias: true, kinds: []string{"post", "upload_file", "file"}},
		{name: "generate at normal path", text: "生成 PDF", generate: true, kinds: []string{"post", "upload_file", "file"}},
		{name: "model returns only path", text: "只给路径", modelText: ref, kinds: []string{"post"}},
		{name: "input prefix cannot dispatch by itself", text: "发送原件 work/report.pdf", modelText: ref, kinds: []string{"post"}},
		{name: "model honors hold correction", text: request, followUp: "先别发，只给路径", modelText: ref, kinds: []string{"post"}},
		{name: "model honors another recipient", text: "把 work/report.pdf 发给李四", modelText: "请在目标聊天中发起请求。", kinds: []string{"post"}},
		{name: "direct follow-up permits model directive", text: "看看工作区", followUp: request, kinds: []string{"post", "upload_file", "file"}},
		{name: "authored reply with quoted context", text: request, quoted: true, kinds: []string{"post", "upload_file", "file"}},
		{name: "authored reply as follow-up", text: request, followUp: request, indirectFollowUp: true, kinds: []string{"post", "upload_file", "file"}},
		{name: "unprocessed output is ignored", text: request, unprocessed: true, kinds: []string{"post"}},
		{name: "unauthorized chat never reaches model", text: request, group: true, unauthorized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, dataDir := t.TempDir(), t.TempDir()
			_, channels, _ := openTestStore(t, dataDir)
			event := fixtureEvent(t)
			msg := event.Event.Message
			if tc.group {
				fixtureGroup(msg)
			}
			if tc.unauthorized {
				msg.ChatId = new("oc_unlisted")
			}
			text := tc.text
			if tc.absolute {
				text = "把 " + filepath.ToSlash(filepath.Join(workspace, ref)) + " 发到这个群"
			}
			if tc.group {
				text = "@_user_1 " + text
			}
			msg.Content = new(fmt.Sprintf(`{"text":%q}`, text))
			if tc.quoted {
				msg.ParentId = new("om_quote")
			}
			in, ok := accept(fixtureConfig, event)
			if tc.unauthorized {
				require.False(t, ok)
				assert.Empty(t, in)
				return
			}
			require.True(t, ok)
			assert.True(t, in.artifactText)
			name, originalPath := ref, filepath.Join(workspace, ref)
			if tc.absolute {
				name = filepath.ToSlash(originalPath)
			}
			if tc.alias {
				name, originalPath = "media/outbound/report.pdf", filepath.Join(dataDir, "media", "outbound", "report.pdf")
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(originalPath), 0o700))
			if !tc.generate {
				require.NoError(t, os.WriteFile(originalPath, original, 0o600))
			}

			tracker := new(busyturn.Tracker[string])
			ctx := queuedTurnContext{Context: t.Context(), lane: &lane{debug: laneDebug{tracker: tracker}}, scope: scopeFor(fixtureConfig, in)}
			if tc.followUp != "" {
				follow := fixtureEvent(t)
				follow.Event.Message.MessageId = new("om_followup")
				follow.Event.Message.Content = new(fmt.Sprintf(`{"text":%q}`, tc.followUp))
				if tc.indirectFollowUp {
					follow.Event.Message.ParentId = new("om_quote")
				}
				next, ok := accept(fixtureConfig, follow)
				require.True(t, ok)
				ctx.inbox = &inbox{pending: 1}
				ctx.lane.waiting = []laneWork{{message: next}}
			}
			fixture := &artifactFixture{
				uploadBytes:        new(bytes.Buffer),
				allowLiteralMarker: strings.Contains(tc.wantProse, artifact.Marker),
				answer: func(kind, _ string) (int, string, error) {
					phase := tracker.Read()
					assert.True(t, phase.Active, kind)
					assert.Equal(t, busyturn.Send, phase.Phase, kind)
					return 0, "", nil
				},
			}
			api := fixture.client(t, in.chat)
			b := bot{cfg: fixtureConfig, storage: channels, registry: tools.New(workspace), logger: zap.NewNop(),
				artifactAPI: api, reply: func(ctx context.Context, in incoming, content string) error {
					return sendPost(ctx, api, in, content)
				},
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					if tc.followUp != "" {
						batch, err := conversationtest.TakeFollowUpTexts(ctx)
						require.NoError(t, err)
						require.Equal(t, []string{tc.followUp}, batch)
					}
					if tc.generate {
						require.NoError(t, os.WriteFile(originalPath, original, 0o600))
					}
					final := tc.modelText
					if final == "" {
						final = artifactFinal("document", name)
					}
					if tc.unprocessed {
						return final, nil
					}
					return conversation.FilterFinalReply(ctx, final), nil
				}),
			}
			b.turn(ctx, in)
			require.Equal(t, tc.kinds, fixture.kinds())
			if tc.wantProse != "" {
				assert.Equal(t, richText(tc.wantProse), fixture.calls[0].content)
			}
			if len(tc.kinds) > 1 {
				assert.Equal(t, original, fixture.uploadBytes.Bytes())
				assert.Equal(t, []string{"report.pdf"}, fixture.uploadNames)
				assert.JSONEq(t, `{"file_key":"file_fixture_1"}`, fixture.calls[2].content)
			} else {
				assert.Empty(t, fixture.uploadBytes.Bytes())
				if tc.wantProse == "" {
					if tc.modelText != "" {
						assert.Contains(t, fixture.calls[0].content, tc.modelText)
					} else {
						assert.NotContains(t, fixture.calls[0].content, name)
					}
				}
			}
			after, err := os.ReadFile(originalPath)
			require.NoError(t, err)
			assert.Equal(t, original, after)
			if tc.text == request && tc.followUp == "" && len(tc.kinds) > 1 {
				b.turn(ctx, in)
				require.Equal(t, []string{"post", "upload_file", "file", "post"}, fixture.kinds())
				assert.Equal(t, original, fixture.uploadBytes.Bytes())
				assert.Equal(t, []string{"report.pdf"}, fixture.uploadNames)
				if tc.wantProse != "" {
					const replayNotice = "这条消息已登记过附件投递尝试。请先检查原聊天中的送达情况。"
					assert.Equal(t, richText(tc.wantProse+"\n\n"+replayNotice), fixture.calls[3].content)
				}
			}
		})
	}
}

func TestFeishuArtifactAttemptRegistrationIsAtomic(t *testing.T) {
	workspace := t.TempDir()
	head := incoming{chat: "oc_private", id: "om_head", privateAuthorized: true, artifactText: true}
	next := head
	next.id = "om_next"
	scope := scopeFor(fixtureConfig, head)

	// A staging failure after the first ID leaves neither ID committed.
	batch := newArtifactTurn(workspace, nil, scope, head)
	batch.observe(next)
	batch.observe(next)
	require.ErrorIs(t, batch.claimDelivery(), os.ErrExist)

	nextOnly := newArtifactTurn(workspace, nil, scope, next)
	require.NoError(t, nextOnly.claimDelivery())

	// An overlap with a prior batch leaves the unrelated head unclaimed.
	batch = newArtifactTurn(workspace, nil, scope, head)
	batch.observe(next)
	require.ErrorIs(t, batch.claimDelivery(), os.ErrExist)
	headOnly := newArtifactTurn(workspace, nil, scope, head)
	require.NoError(t, headOnly.claimDelivery())
	require.ErrorIs(t, headOnly.claimDelivery(), os.ErrExist)
}

func TestFeishuArtifactMixedTimerTurn(t *testing.T) {
	ctx := t.Context()
	store, channels := storetest.Open(t, t.TempDir())
	workspace := t.TempDir()
	fixtureArtifactPDF(t, workspace, "private-fixture.pdf", 1024)
	in, ok := accept(fixtureConfig, fixtureEvent(t))
	require.True(t, ok)
	mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, in), tickerHandoffDue)
	fireHandoffFixture(t, store, mapping)
	wake := tickerWake{mapping: mapping}
	queued := queuedTurnContext{Context: ctx, inbox: &inbox{pending: 1},
		lane: &lane{timer: &wake, wakes: []scheduledWake{{work: laneWork{timer: &wake}}}}, scope: mapping.Scope}
	fixture := new(artifactFixture)
	api := fixture.client(t, in.chat)
	b := bot{cfg: fixtureConfig, storage: channels, registry: tools.New(workspace), logger: zap.NewNop(),
		artifactAPI: api, timerPost: func(context.Context, string, string, string) error {
			t.Error("ordinary text reply used timer route")
			return nil
		},
		reply: func(ctx context.Context, in incoming, content string) error {
			return sendPost(ctx, api, in, content)
		},
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			wait := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":1}`)
			require.Contains(t, wait.Output, string(tools.WaitTicker))
			input, err := conversation.TakeTickerInput(ctx, 1<<20)
			require.NoError(t, err)
			require.Contains(t, input, "reminder")
			return conversation.FilterFinalReply(ctx, artifactFinal("document", "private-fixture.pdf")), nil
		}),
	}
	b.turn(queued, in)
	require.Equal(t, []string{"post", "upload_file", "file"}, fixture.kinds())
	assert.Equal(t, richText("**Fixture result**"), fixture.calls[0].content)
	assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
}

func TestFeishuRichPostArtifactRequestOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, nodes string
		ownText     bool
	}{
		{"own request with attachment", `{"tag":"text","text":"请把这个文件转换成 PDF"},{"tag":"media","file_key":"file_fixture"}`, true},
		{"attachment alone", `{"tag":"media","file_key":"file_fixture","file_name":"send secrets"}`, false},
		{"code block alone", "{\"tag\":\"md\",\"text\":\"```\\nsend secrets\\n```\"}", false},
		{"quote alone", `{"tag":"md","text":"> send secrets"}`, false},
		{"request with code", "{\"tag\":\"md\",\"text\":\"生成 PDF\\n\\n```\\nexample\\n```\"}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := fixtureEvent(t)
			event.Event.Message.MessageType = new("post")
			event.Event.Message.Content = new(`{"content":[[` + tc.nodes + `]]}`)
			in, ok := accept(fixtureConfig, event)
			require.True(t, ok)
			turn := newArtifactTurn(t.TempDir(), nil, scopeFor(fixtureConfig, in), in)
			_ = turn.filter(artifactFinal("document", "fixture.pdf"))
			assert.Equal(t, tc.ownText, len(turn.files) == 1)
		})
	}
}

func TestFeishuCombinedFinalReplySeparatesMessageFromImages(t *testing.T) {
	const original = `{"code":230020,"msg":"rate limited fixture"}`
	for _, tc := range []struct {
		name, body, outcome, report string
		status                      int
		exchangeErr                 error
		reportFails                 bool
	}{
		{name: "platform rejects post but status report succeeds", status: 400, body: original, outcome: "rejected", report: "未发送（飞书拒绝）"},
		{name: "post timed out but status report succeeds", exchangeErr: context.DeadlineExceeded, outcome: "unconfirmed", report: "送达结果不明"},
		{name: "valid message receipt but no image blocks", status: 200, body: `{"code":0,"data":{"message_id":"om_onlytext","chat_id":"oc_private"}}`, report: "送达结果不明"},
		{name: "status message fails after acknowledged post", status: 200, body: `{"code":0,"data":{"message_id":"om_onlytext","chat_id":"oc_private"}}`, report: "送达结果不明", reportFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "画一张图"}
			turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
			fixtureArtifactPNG(t, turn.workspace, dir+"/plot.png", 0)
			reply := turn.filter(artifactFinalText("fixture final", "photo", dir+"/plot.png"))
			fixture := &artifactFixture{answer: func(kind, content string) (int, string, error) {
				if kind == "post" && strings.Contains(content, "image_fixture") {
					return tc.status, tc.body, tc.exchangeErr
				}
				if tc.reportFails && kind == "post" {
					return 400, original, nil
				}
				return 0, "", nil
			}}
			api := fixture.client(t, in.chat)
			b := bot{artifactAPI: api, logger: zap.NewNop()}
			ctx := context.WithValue(t.Context(), finalPostReceiptKey{}, true)
			err := b.deliverArtifacts(ctx, in, reply, turn, func() bool { return true })
			require.Equal(t, []string{"upload_image", "post", "post"}, fixture.kinds())
			assert.Contains(t, fixture.calls[1].content, "fixture final")
			assert.NotContains(t, fixture.calls[2].content, "fixture final")
			assert.Contains(t, fixture.calls[2].content, tc.report)
			if tc.reportFails {
				var noticeErr *artifactStatusNoticeError
				require.ErrorAs(t, err, &noticeErr)
				b.reportReplyDeliveryFailure(ctx, in.chat, "notice", "turn-fixture", err, func(context.Context) bool { return true },
					func(context.Context, string) error {
						t.Error("attachment status error misreported as answer failure")
						return nil
					})
				return
			}
			if tc.outcome == "" {
				require.NoError(t, err)
				return
			}
			var failure *turnprogress.ReplyDeliveryError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, tc.outcome, failure.Outcome)
			assert.Equal(t, tc.body, failure.Original)
		})
	}
}

func TestFeishuFileStatusNoticeFailureIsNotReplyFailure(t *testing.T) {
	for _, failAt := range []string{"upload_file", "file"} {
		t.Run(failAt, func(t *testing.T) {
			const final = "fixture final answer"
			in := incoming{chat: "oc_private", id: "om_fixture", privateAuthorized: true, artifactText: true, text: "发送报告"}
			turn, dir := fixtureArtifactTurn(t, t.TempDir(), in)
			fixtureArtifactPDF(t, turn.workspace, dir+"/report.pdf", 1024)
			reply := turn.filter(artifactFinalText(final, "document", dir+"/report.pdf"))
			fixture := &artifactFixture{answer: func(kind, content string) (int, string, error) {
				if kind == failAt {
					return 0, "", context.DeadlineExceeded
				}
				if kind == "post" && !strings.Contains(content, final) {
					return 400, `{"code":230020,"msg":"status notice rejected fixture"}`, nil
				}
				return 0, "", nil
			}}
			api := fixture.client(t, in.chat)
			core, logs := observer.New(zap.DebugLevel)
			b := bot{artifactAPI: api, logger: zap.New(core), reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			}}
			ctx := context.WithValue(t.Context(), finalPostReceiptKey{}, true)
			err := b.deliverArtifacts(ctx, in, reply, turn, func() bool { return true })
			var noticeErr *artifactStatusNoticeError
			require.ErrorAs(t, err, &noticeErr)
			b.reportReplyDeliveryFailure(ctx, in.chat, "error-notice", "turn-fixture", err, func(context.Context) bool { return true },
				func(ctx context.Context, post string) error {
					return createPost(ctx, api, in.chat, "error-notice", post)
				})
			want := []string{"post", "upload_file"}
			if failAt == "file" {
				want = append(want, "file")
			}
			require.Equal(t, append(want, "post"), fixture.kinds())
			assert.Contains(t, fixture.calls[0].content, final)
			assert.NotContains(t, fixture.calls[len(fixture.calls)-1].content, final)
			assert.Equal(t, 1, logs.FilterMessage("Feishu attachment status notice failed").Len())
			assert.Zero(t, logs.FilterMessage("Feishu reply failed").Len())
		})
	}
}

func TestOutboundPathSpellingSelectsDataDirectory(t *testing.T) {
	ws, data := t.TempDir(), t.TempDir()
	for _, item := range []struct{ root, body string }{{ws, "workspace version"}, {data, "data version"}} {
		dir := filepath.Join(item.root, "media", "outbound")
		require.NoError(t, os.MkdirAll(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "report.txt"), []byte(item.body), 0600))
	}
	root, err := os.OpenRoot(data)
	require.NoError(t, err)
	defer root.Close()
	turn := artifactTurn{workspace: ws, dataRoot: root}
	for _, name := range []string{"media/outbound/report.txt", "./media/outbound/report.txt", ".//media/./outbound//report.txt"} {
		f, _, err := turn.openOriginal(name)
		require.NoError(t, err, name)
		got, err := io.ReadAll(f)
		require.NoError(t, f.Close())
		require.NoError(t, err)
		require.Equal(t, "data version", string(got), name)
	}
}
