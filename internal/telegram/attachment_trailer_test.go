package telegram

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func testAttachmentMarker(kind, path, caption string) string {
	args, _ := json.Marshal(struct {
		Kind    string `json:"kind"`
		Path    string `json:"path"`
		Caption string `json:"caption,omitempty"`
	}{kind, path, caption})
	return attachmentMarker + " " + string(args) + " -->"
}

func TestAttachmentTrailer(t *testing.T) {
	const body = "**The report is ready.**"
	doc := outboundAttachment{"document", "media/outbound/周 报.pdf", "Weekly <report>"}
	photo := outboundAttachment{"photo", "media/outbound/plot.png", ""}
	marker := testAttachmentMarker(doc.kind, doc.path, doc.caption)
	other := testAttachmentMarker(photo.kind, photo.path, "")
	for _, tc := range []struct {
		name, reply, want string
		files             []outboundAttachment
		invalid           bool
	}{
		{name: "single document", reply: body + "\n\n" + marker, want: body, files: []outboundAttachment{doc}},
		{name: "contiguous trailer with CRLF", reply: body + "\r\n\r\n" + marker + "\r\n" + other + "\r\n", want: body, files: []outboundAttachment{doc, photo}},
		{name: "ordinary text", reply: body},
		{name: "ordinary links", reply: "[report](media/outbound/report.pdf)\n\n![photo](tg://photo?id=example)"},
		{name: "bare path", reply: "media/outbound/report.pdf"},
		{name: "inline code", reply: body + "\n\n`" + marker + "`"},
		{name: "inline Markdown", reply: body + "\n\n- " + marker},
		{name: "blockquote", reply: body + "\n\n> " + marker},
		{name: "quoted text", reply: body + "\n\n“" + marker + "”"},
		{name: "backtick fence", reply: body + "\n\n```md\n\n" + marker + "\n```"},
		{name: "tilde fence", reply: body + "\n\n  ~~~~markdown\n\n" + marker + "\n~~~~~"},
		{name: "unclosed fence", reply: body + "\n\n```\n\n" + marker},
		{name: "short fence inside longer fence", reply: body + "\n\n````markdown\n```\n\n" + marker},
		{name: "fence with CR", reply: body + "\r```\n\n" + marker},
		{name: "indented code", reply: body + "\n\n    " + marker + "\n\t" + other},
		{name: "all indented code", reply: "    " + body + "\n\n    " + marker},
		{name: "HTML preformatted example", reply: body + "\n\n<PRE><code>\n\n" + marker + "\n</code></PRE>"},
		{name: "HTML quote", reply: body + "\n\n<blockquote expandable>\n\n" + marker},
		{name: "HTML multiline comment", reply: body + "\n\n<!-- example\n\n" + marker + "\n-->"},
		{name: "trailer after fence", reply: "```md\n\n" + marker + "\n```\n\n" + other, want: "```md\n\n" + marker + "\n```", files: []outboundAttachment{photo}},
		{name: "no body", reply: marker, invalid: true},
		{name: "middle line", reply: body + "\n\n" + marker + "\n\nMore.", want: body + "\n\n\nMore.", invalid: true},
		{name: "missing blank line", reply: body + "\n" + marker, want: body, invalid: true},
		{name: "noncontiguous trailer", reply: body + "\n\n" + marker + "\n\n" + other, want: body, invalid: true},
		{name: "duplicate path", reply: body + "\n\n" + marker + "\n" + testAttachmentMarker("photo", doc.path, ""), want: body, invalid: true},
		{name: "more than the old count limit", reply: body + "\n\n" + marker + "\n" + other + "\n" +
			testAttachmentMarker("document", "media/outbound/a", "") + "\n" + testAttachmentMarker("document", "media/outbound/b", ""), want: body, files: []outboundAttachment{doc, photo, {"document", "media/outbound/a", ""}, {"document", "media/outbound/b", ""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, files, invalid := attachmentTrailer(tc.reply)
			want := tc.want
			if want == "" && !tc.invalid {
				want = tc.reply
			}
			if text != want || !slices.Equal(files, tc.files) || invalid != tc.invalid {
				t.Fatalf("unexpected result: text = %q, files = %+v, invalid = %t", text, files, invalid)
			}
		})
	}
	for _, tc := range []struct{ name, payload string }{
		{"extra argument", `{"kind":"photo","path":"media/outbound/plot.png","chat_id":123}`},
		{"duplicate key", `{"kind":"photo","path":"other","path":"media/outbound/plot.png"}`},
		{"wrong case", `{"kind":"photo","Path":"media/outbound/plot.png"}`},
		{"invalid kind", `{"kind":"video","path":"media/outbound/plot.png"}`},
		{"non-string caption", `{"kind":"photo","path":"media/outbound/plot.png","caption":null}`},
		{"null object", `null`},
		{"trailing JSON", `{"kind":"photo","path":"media/outbound/plot.png"}{}`},
		{"html close", `{"kind":"photo","path":"media/outbound/plot.png","caption":"--!>"}`},
		{"long caption", `{"kind":"photo","path":"media/outbound/plot.png","caption":"` + strings.Repeat("🙂", 513) + `"}`},
		{"bad JSON", `{"kind":"photo"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := body + "\n\n" + other + "\n" + attachmentMarker + " " + tc.payload + " -->"
			if text, files, invalid := attachmentTrailer(reply); text != body || len(files) != 0 || !invalid {
				t.Fatalf("malformed trailer accepted: %q, %+v, %t", text, files, invalid)
			}
		})
	}
}
