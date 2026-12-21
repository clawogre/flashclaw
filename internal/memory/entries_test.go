package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type recordingEntries struct {
	entries []string
	failOn  string
}

func (r *recordingEntries) Existing(context.Context, time.Time) (string, error) { return "", nil }

func (r *recordingEntries) Add(_ context.Context, _ time.Time, text string) (string, error) {
	if text == r.failOn {
		return "", errors.New("unavailable")
	}
	r.entries = append(r.entries, text)
	return "viking://user/default/resources/fc/fixture", nil
}

func TestPartialEntryPublication(t *testing.T) {
	day := time.Now()
	r := &recordingEntries{failOn: "# [事实] B"}
	var reported []string
	record := func(uri string) { reported = append(reported, uri) }
	run := func(response string) error {
		entries, err := decodeEntries(response)
		if err != nil {
			return err
		}
		return publishEntries(t.Context(), r, day, entries, record)
	}
	err := run(`[{"type":"事实","title":"A","body":"","refs":[]},{"type":"事实","title":"B","body":"","refs":[]},{"type":"事实","title":"C","body":"","refs":[]}]`)
	require.ErrorContains(t, err, "2/3")
	require.Equal(t, []string{"# [事实] A"}, r.entries)
	require.Len(t, reported, 1)
	for _, bad := range []string{`null`, `{"items":[]}`, `["uncommitted",null]`, `["uncommitted","  "]`} {
		require.Error(t, run(bad))
		require.Len(t, r.entries, 1)
	}
	require.NoError(t, run(`[]`))
	r.failOn = ""
	require.NoError(t, run(`[{"type":"经验","title":"B","body":"- detail","refs":[]},{"type":"决定","title":"C","refs":[]}]`))
	require.Equal(t, []string{"# [事实] A", "# [经验] B\n\n- detail", "# [决定] C"}, r.entries)
}

func TestStructuredMemoryEntries(t *testing.T) {
	entries, err := decodeEntries(`[{"type":"状态","title":"阳台漏水：已更换密封条","body":"更换后还没下雨，防漏效果待确认。","refs":["viking://resources/home/阳台维修记录.md","https://example.com/seal-installation"]}]`)
	require.NoError(t, err)
	require.Equal(t, []string{`# [状态] 阳台漏水：已更换密封条

更换后还没下雨，防漏效果待确认。

引用：
- viking://resources/home/阳台维修记录.md
- https://example.com/seal-installation`}, entries)
	entries, err = decodeEntries(`[{"type":"事实","title":"Standalone","body":"","refs":[]},{"type":"偏好","title":"See also","refs":["http://example.com/note?q=1#ref"]}]`)
	require.NoError(t, err)
	require.Equal(t, []string{"# [事实] Standalone", "# [偏好] See also\n\n引用：\n- http://example.com/note?q=1#ref"}, entries)
	for _, bad := range []string{
		`["legacy note"]`, `[{"type":"其他","title":"A","refs":[]}]`, `[{"type":"事实","title":" ","refs":[]}]`,
		`[{"type":"事实","title":"multi\nline","refs":[]}]`, `[{"type":"事实","title":"multi\u2028line","refs":[]}]`,
		`[{"type":"事实","title":"A","refs":null}]`, `[{"type":"事实","title":"A","refs":["ftp://example.test/note"]}]`,
		`[{"type":"事实","title":"A","refs":["https://"]}]`, `[{"type":"事实","title":"A","refs":["relative/path"]}]`,
		`[{"type":"事实","title":"A","refs":["https://example.com/\n- next"]}]`,
	} {
		got, err := decodeEntries(bad)
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func TestStructuredMemoryLesson(t *testing.T) {
	entries, err := decodeEntries(`[
		{"type":"教训","title":"未验证前不要宣称交付成功","body":"仅看到构建完成就宣称交付成功。用户指出下载链接还不可用；下次先验证附件能下载，再报告交付完成。","refs":["https://example.com/release"]},
		{"type":"经验","title":"用合成样本验证展示格式","body":"","refs":[]}
	]`)
	require.NoError(t, err)
	require.Equal(t, []string{`# [教训] 未验证前不要宣称交付成功

仅看到构建完成就宣称交付成功。用户指出下载链接还不可用；下次先验证附件能下载，再报告交付完成。

引用：
- https://example.com/release`, `# [经验] 用合成样本验证展示格式`}, entries)
}

func TestStructuredMemoryLocalReferences(t *testing.T) {
	const imageID = "0123456789abcdef0123456789abcdef01234567.webp"
	const file = "file:///tmp/flashclaw-memory-fixture/missing%20file.pdf"
	const localFile = "file://localhost/tmp/另一份报告.pdf"
	const image = "image://" + imageID

	entries, err := decodeEntries(`[{"type":"事实","title":"附件引用","body":"","refs":["` + file + `","` + image + `","` + localFile + `"]}]`)
	require.NoError(t, err)
	require.Equal(t, []string{"# [事实] 附件引用\n\n引用：\n- " + file + "\n- " + image + "\n- " + localFile}, entries)

	for _, bad := range []string{
		"file://", "file:/tmp/report.pdf", "file:report.pdf", "file://localhost", "file://server/tmp/report.pdf",
		"file://localhost:123/tmp/report.pdf", "file://user@localhost/tmp/report.pdf", "file:///tmp/%00report.pdf",
		"file:///tmp/raw space.pdf", "file:///tmp/bad%zz.pdf",
		"image://", "image://not-an-id.png", "image://0123456789abcdef0123456789abcdef01234567.pdf",
		"image:///" + imageID, image + "/other", image + "?q=1", image + "#ref",
	} {
		t.Run(bad, func(t *testing.T) {
			got, err := decodeEntries(`[
				{"type":"事实","title":"有效条目","refs":["` + image + `"]},
				{"type":"事实","title":"无效条目","refs":["` + bad + `"]}
			]`)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}
