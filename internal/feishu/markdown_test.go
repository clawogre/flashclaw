package feishu

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRichTextKeepsSmileMarkerLiteral(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"marker only", ":feishu-SMILE:"},
		{"repeated with whitespace", "  :feishu-SMILE:  :feishu-SMILE: "},
		{"mixed Unicode", "世界 :feishu-SMILE: 👩‍💻"},
		{"Markdown", "**你好** :feishu-SMILE:"},
		{"list", "- 你好 :feishu-SMILE:"},
		{"inline code", "` :feishu-SMILE: `"},
		{"fenced code", "```\n:feishu-SMILE:\n```"},
		{"indented code", "    :feishu-SMILE:"},
		{"multiline", "你好\n:feishu-SMILE:"},
		{"tab", "你好\t:feishu-SMILE:"},
		{"link", "[example](https://example.org) :feishu-SMILE:"},
		{"bare address", "example.org :feishu-SMILE:"},
		{"email address", "user@example.org :feishu-SMILE:"},
		{"escape", `\:feishu-SMILE: :feishu-SMILE:`},
		{"unknown", ":feishu-WINK: :feishu-SMILE:"},
		{"wrong case", ":feishu-smile:"},
		{"brackets", "[OK] :feishu-SMILE:"},
		{"Unicode only", "你好 👋"},
		{"attached on left", "你好:feishu-SMILE:"},
		{"attached on right", ":feishu-SMILE:你好"},
		{"punctuation", "你好， :feishu-SMILE:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, tc.input, tc.input)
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
		{"link destination and title", `[文档](https://example.org/page(a)?q=1&b=2#part "标题")`},
		{"literal addresses", "`ssh://git@example.org/team/repo.git` 和 `git clone git@example.org:team/repo.git`"},
		{"email", "Email user@example.org."},
		{"angle destination and title", `[文档](<HTTPS://example.org/a> "标题")`},
		{"web link with entities", `[文档](https&colon;//example.org/?a=1&amp;b=2)`},
		{"escaped punctuation", "\\- \\*字面星号\\* 和 \\_字面下划线\\_"},
		{"Go types mixed with formatted prose", "- **映射**：`map[string]int`\n\n```go\nvar names []string\n```\n\n**继续**"},
		{"numeric subscript", "读取 `items[0]`。"},
		{"numeric comparisons", "```go\nif len(items) < 2 || items[0] <= 0 {\n    return\n}\n```"},
		{"empty", ""},
		{"reference link", "[文档][ref]\n\n[ref]: https://example.org/path"},
		{"encoded angle brackets", "&lt;span&gt;"},
		{"code", "行内：``a` \\* & b``\n\n```go\nx := \"\\\\ *foo*\"\n```\n\n**结尾**"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, tc.text, tc.text)
		})
	}
}

func TestRichTextEscapesFeishuExtensions(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"mention", `<at user_id="all"></at>`, `\<at user_id="all">\</at>`},
		{"escaped mention", `\<at user_id="all">Name\</at>`, `\<at user_id="all">Name\</at>`},
		{"image key", `![图](img_v3_fixture)`, `\!\[图]\(img_v3_fixture)`},
		{"encoded mention", `&lt;at user_id=&quot;all&quot;&gt;&#60;/at&gt;`, `\<at user_id=&quot;all&quot;&gt;\</at&gt;`},
		{"mention with encoded escape", `&#92;&lt;at user_id="all"&gt;`, `\<at user_id="all"&gt;`},
		{"encoded image", `&#x21;&lbrack;图&#93;&#40;img_v3_fixture&#41;`, `\!\[图&#93;\(img_v3_fixture&#41;`},
		{"escaped image bracket", `!\[图](https://example.org/logo.png)`, `\!\[图](https://example.org/logo.png)`},
		{"web image", `![图](https://example.org/logo.png?a=1&b=2)`, `\!\[图](https://example.org/logo.png?a=1&b=2)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, "**前文**\n"+tc.input+"\n_后文_", "**前文**\n"+tc.want+"\n_后文_")
		})
	}
}

func TestRichTextEscapesNonWebDestinations(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"custom scheme", `[应用](feishu://fixture)`, `[应用]\(feishu://fixture)`},
		{"encoded scheme and delimiter", `[应用]&#40;mailto&#58;user@example.org)`, `[应用]\(mailto&#58;user@example.org)`},
		{"relative target with title", `[文档](../doc "标题")`, `[文档]\(../doc "标题")`},
		{"network-path target", `[文档](<//example.org/path>)`, `[文档]\(<//example.org/path>)`},
		{"fragment target", `[文档](#intro)`, `[文档]\(#intro)`},
		{"reference destination", "[文档][ref]\n\n[ref]&#58; /doc", "[文档][ref]\n\n[ref]\\: /doc"},
		{"angle autolink", `&lt;ssh://git@example.org/team/repo.git&gt;`, `\<ssh://git@example.org/team/repo.git&gt;`},
		{"already escaped", `[文档]\(../doc)`, `[文档]\(../doc)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const before = "**前文** [Web](https://example.org)\n"
			const after = "\n_后文_ `git clone git@example.org:team/repo.git` user@example.org"
			assertSinglePostNode(t, before+tc.input+after, before+tc.want+after)
		})
	}
}

func TestRichTextCodeBoundaries(t *testing.T) {
	const link = "[app](feishu://fixture)"
	const guarded = "[app]\\(feishu://fixture)"
	for _, tc := range []struct {
		name, input, want string
	}{
		{"exact inline run", "``a` " + link + "`` " + link, "``a` " + link + "`` " + guarded},
		{"multiline inline", "`first\n" + link + "` " + link, "`first\n" + link + "` " + guarded},
		{"unmatched opener", "`` " + link + " `", "`` " + guarded + " `"},
		{"blank line breaks inline", "`first\n \t\n" + link + " `", "`first\n \t\n" + guarded + " `"},
		{"escaped opener", "\\` " + link + " `", "\\` " + guarded + " `"},
		{"escaped first tick of run", "\\`` " + link + " ` " + link, "\\`` " + link + " ` " + guarded},
		{"backslash before inline closer", "` " + link + " \\` " + link, "` " + link + " \\` " + guarded},
		{"encoded ticks are literal", "&#96;" + link + "&grave;", "&#96;" + guarded + "&grave;"},
		{"backtick fence lengths and closing line", "   ````go\n```\n```` text\n" + link + "\n `````\t\n" + link,
			"   ````go\n```\n```` text\n" + link + "\n `````\t\n" + guarded},
		{"tilde fence and CRLF", " ~~~sh\r\n```\r\n" + link + "\r\n ~~~~\r\n" + link,
			" ~~~sh\r\n```\r\n" + link + "\r\n ~~~~\r\n" + guarded},
		{"unclosed fence", link + "\n```go\n" + link, guarded + "\n```go\n" + link},
		{"midline tildes", "text ~~~sh\n" + link, "text ~~~sh\n" + guarded},
		{"backticks in fence info", "```go`text\n" + link, "```go`text\n" + guarded},
		{"entity delimiters within raw code", "`[label]&#40;/doc) &lt;ssh://host&gt;` &lt;ssh://host&gt;",
			"`[label]&#40;/doc) &lt;ssh://host&gt;` \\<ssh://host&gt;"},
		{"reference inside and after fence", "```\n[ref]: /doc\n```\n[ref]: /doc",
			"```\n[ref]: /doc\n```\n[ref]\\: /doc"},
		{"reference and angle inside inline", "`[ref]: /doc <ssh://host>`\n[ref]: /doc\n<ssh://host>",
			"`[ref]: /doc <ssh://host>`\n[ref]\\: /doc\n\\<ssh://host>"},
		{"real link with code label", "[`handlers[i](ctx)`](../doc) [Web](https://example.org)",
			"[`handlers[i](ctx)`]\\(../doc) [Web](https://example.org)"},
		{"Feishu extensions inside code", "`<at user_id=\"all\"></at> ![pic](img_v3_fixture)`",
			"`\\<at user_id=\"all\">\\</at> \\!\\[pic](img_v3_fixture)`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSinglePostNode(t, tc.input, tc.want)
		})
	}
}

func assertSinglePostNode(t *testing.T, input, text string) {
	t.Helper()
	want := map[string]any{
		"zh_cn": map[string]any{
			"content": [][]map[string]string{{{"tag": "md", "text": text}}},
		},
	}
	expected, err := json.Marshal(want)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), richText(input))
}
