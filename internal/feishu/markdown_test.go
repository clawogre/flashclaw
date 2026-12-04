package feishu

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRichTextInlineSmile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		content string
	}{
		{"marker only", ":feishu-SMILE:", `[{"tag":"emotion","emoji_type":"SMILE"}]`},
		{"repeated with whitespace", "  :feishu-SMILE:  :feishu-SMILE: ",
			`[{"tag":"text","text":"  "},{"tag":"emotion","emoji_type":"SMILE"},{"tag":"text","text":"  "},{"tag":"emotion","emoji_type":"SMILE"},{"tag":"text","text":" "}]`},
		{"Unicode", "世界 :feishu-SMILE: 👩‍💻",
			`[{"tag":"text","text":"世界 "},{"tag":"emotion","emoji_type":"SMILE"},{"tag":"text","text":" 👩‍💻"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.JSONEq(t, `{"zh_cn":{"content":[`+tc.content+`]}}`, richText(tc.input))
		})
	}
}

func TestRichTextInlineSmileFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		tag   string
	}{
		{"Markdown", "**你好** :feishu-SMILE:", "md"},
		{"list", "- 你好 :feishu-SMILE:", "md"},
		{"inline code", "` :feishu-SMILE: `", "md"},
		{"fenced code", "```\n:feishu-SMILE:\n```", "md"},
		{"indented code", "    :feishu-SMILE:", "md"},
		{"multiline", "你好\n:feishu-SMILE:", "md"},
		{"tab", "你好\t:feishu-SMILE:", "md"},
		{"link", "[example](https://example.org) :feishu-SMILE:", "md"},
		{"bare address", "example.org :feishu-SMILE:", "md"},
		{"email address", "user@example.org :feishu-SMILE:", "text"},
		{"escape", `\:feishu-SMILE: :feishu-SMILE:`, "md"},
		{"unknown", ":feishu-WINK: :feishu-SMILE:", "md"},
		{"wrong case", ":feishu-smile:", "md"},
		{"brackets", "[OK] :feishu-SMILE:", "text"},
		{"Unicode only", "你好 👋", "md"},
		{"attached on left", "你好:feishu-SMILE:", "md"},
		{"attached on right", ":feishu-SMILE:你好", "md"},
		{"punctuation", "你好， :feishu-SMILE:", "md"},
		{"mention", `<at user_id="all"></at> :feishu-SMILE:`, "text"},
		{"image", "![图](img_fixture) :feishu-SMILE:", "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, tc.input, tc.tag)
		})
	}
}

func TestRichTextMarkdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"mixed reply", "开头\n下一行\n\n- **刚聊过的**：你好\n- *补充*\n\n1. 第一项\n2. 第二项\n\n**[文档](https://example.org/path?a=1&b=2#intro)**"},
		{"web links", "[文档](http://example.org:8080/doc)\n<https://example.org/help>\nhttps://example.org\nwww.example.org"},
		{"escaped punctuation", "\\- \\*字面星号\\* 和 \\_字面下划线\\_"},
		{"Go types mixed with formatted prose", "- **映射**：`map[string]int`\n\n```go\nvar names []string\n```\n\n**继续**"},
		{"numeric subscript", "读取 `items[0]`。"},
		{"numeric comparisons", "```go\nif len(items) < 2 || items[0] <= 0 {\n    return\n}\n```"},
		{"code", "行内：``a` \\* & b``\n\n```go\nx := \"\\\\ *foo*\"\n```\n\n**结尾**"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, tc.text, "md")
		})
	}
}

func TestRichTextFallsBackWithOriginalText(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"mention user", `<at user_id="ou_example">Name</at>`},
		{"mention everyone", `<at user_id="all"></at>`},
		{"escaped mention", `\<at user_id="all"></at>`},
		{"encoded mention", `&lt;at user_id="all"&gt;&lt;/at&gt;`},
		{"encoded twice", `&amp;lt;at user_id="all"&amp;gt;`},
		{"image extension", `![飞书](img_v3_example)`},
		{"image web URL", `![图](https://example.org/logo.png)`},
		{"escaped image", `\!\[图](https://example.org/logo.png)`},
		{"encoded image punctuation", `&#33;&#91;图&#93;(img_v3_example)`},
		{"inline code example", "`<at user_id=\"all\"></at>`"},
		{"fenced example", "```md\n![图](img_v3_example)\n```"},
		{"reference link", "[文档][ref]\n\n[ref]: https://example.org"},
		{"shortcut reference", "[文档]\n\n[文档]: javascript:alert(1)"},
		{"numeric inline link", "items[0](javascript:alert(1))"},
		{"numeric reference use", "items[0]\n\n[0]: /path"},
		{"numeric reference definition", "items[0]: /path"},
		{"spaced angle sequence", `x < at user_id="all">`},
		{"Go type with reference definition", "`map[string]int`\n\n[string]: /path"},
		{"Go slice with unknown link", "`[]string` [文档](/path)"},
		{"Go fence with extension image", "```go\nvar names []string\n// ![图](img_v3_example)\n```"},
		{"Go fence with encoded mention", "```go\nvar names []string\n// &lt;at user_id=\"all\"&gt;\n```"},
		{"Go inline code with mention", "`map[string]int <at user_id=\"all\"></at>`"},
		{"relative link", "[文档](/path)"},
		{"protocol relative link", "[文档](//example.org/path)"},
		{"encoded link scheme", "[文档](javascript&#58;void%200)"},
		{"non-web autolink", "<ftp://example.org/path>"},
		{"bare non-web address", "ftp://example.org/path"},
		{"email address", "user@example.org"},
		{"ambiguous host", "[文档](https://example.org@other.example/path)"},
		{"invalid port", "[文档](https://example.org:99999)"},
		{"incomplete link", "[文档](https://example.org"},
		{"raw HTML", "<span>正文</span>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, "**前文**\n"+tc.text+"\n_后文_", "text")
		})
	}
	t.Run("empty reply", func(t *testing.T) {
		assertSinglePostNode(t, "", "text")
	})
}

func assertSinglePostNode(t *testing.T, input, tag string) {
	t.Helper()
	want := map[string]any{
		"zh_cn": map[string]any{
			"content": [][]map[string]string{{{"tag": tag, "text": input}}},
		},
	}
	expected, err := json.Marshal(want)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), richText(input))
}
