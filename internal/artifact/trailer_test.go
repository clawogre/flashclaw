package artifact

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTrailerAfterListFence(t *testing.T) {
	const marker = Marker + ` {"kind":"document","path":"work/report.pdf"} -->`
	for _, tc := range []struct {
		name, body, separator string
		accepted, invalid     bool
	}{
		{name: "explicit close", body: "- ```text\n  example\n  ```", separator: "\n\n", accepted: true},
		{name: "ordered list and longer close", body: "1) ~~~text\n   " + marker + "\n    ~~~~", separator: "\n\n", accepted: true},
		{name: "numbered sibling opens fence", body: "1. Prepare\n2. ```go\n   handlers[i](ctx)\n   ```", separator: "\n\n", accepted: true},
		{name: "ordered list starts at two after ATX heading", body: "## Report\n2. ```\n   " + marker + "\n   ```", separator: "\n\n", accepted: true},
		{name: "numbered sibling after lazy continuation", body: "1. Prepare\nthe report\n2. ```\n   " + marker + "\n   ```", separator: "\n\n", accepted: true},
		{name: "numbered sibling after lazy version", body: "1. Prepare\n2.1 release\n2. ```\n   " + marker + "\n   ```", separator: "\n\n", accepted: true},
		{name: "numbered sibling after lazy decimal", body: "1. Prepare\n3.14 is the estimate\n2. ```\n   example\n   ```", separator: "\n\n", accepted: true},
		{name: "parenthesized sibling after lazy version", body: "1) Prepare\n2.1 release\n2) ```\n   " + marker + "\n   ```", separator: "\n\n", accepted: true},
		{name: "outer sibling after lazy dedent from nested list", body: "1. Prepare\n   - details\nmore details\n2. ```\n   example\n   ```", separator: "\n\n", accepted: true},
		{name: "sibling after indented continuation", body: "1. Prepare\n   the report\n2. ```\n   " + marker + "\n   ```", separator: "\n\n", accepted: true},
		{name: "nested sibling opens fence", body: "- 1) Prepare\n  2) ```\n     example\n     ```", separator: "\n\n", accepted: true},
		{name: "dedent returns to outer sibling", body: "1. Prepare\n   - details\n2. ```\n   example\n   ```", separator: "\n\n", accepted: true},
		{name: "nested fence on continuation line", body: "1. Prepare\n2. Run\n   ```\n   example\n   ```", separator: "\n\n", accepted: true},
		{name: "same-line nested list", body: "- - ```\n    example\n    ```", separator: "\n\n", accepted: true},
		{name: "short and annotated delimiters stay inside code", body: "- ````\n  ```\n  ```` text\n  ````", separator: "\n\n", accepted: true},
		{name: "unclosed list fence ends on dedent", body: "- ```\r\n  example  \r\n\t" + marker, separator: "\r\n\r\n", accepted: true},
		{name: "mixed line endings survive removal", body: "Prose\r\n\r+ ~~~\n  example\r  ~~~", separator: "\r\n\r", accepted: true},
		{name: "dedented fence opens a top-level example", body: "- ```\n  example\n```", separator: "\n\n"},
		{name: "top-level HTML after dedent", body: "- ```\n  example\n<PRE>", separator: "\n\n"},
		{name: "noninitial ordered number cannot interrupt prose", body: "Example\n2. ```\n   ```", separator: "\n\n"},
		{name: "heading-like prose cannot be interrupted", body: "##Report\n2. ```\n   ```", separator: "\n\n"},
		{name: "changed delimiter cannot continue ordered list", body: "1. Prepare\n2) ```\n   ```", separator: "\n\n"},
		{name: "lazy continuation cannot bridge a delimiter change", body: "1. Prepare\nthe report\n2) ```\n   ```", separator: "\n\n"},
		{name: "lazy version cannot bridge a delimiter change", body: "1. Prepare\n2.1 release\n2) ```\n   ```", separator: "\n\n"},
		{name: "parenthesized list rejects a dot sibling after lazy version", body: "1) Prepare\n2.1 release\n2. ```\n   ```", separator: "\n\n"},
		{name: "lazy version cannot lend indent to a parenthesized list's bare fence", body: "1) Prepare\n2.1 release\n   ```\n   example", separator: "\n\n"},
		{name: "lazy version cannot lend indent to a bare fence", body: "1. Prepare\n2.1 release\n   ```\n   example", separator: "\n\n"},
		{name: "blank before dedented prose ends the list paragraph", body: "1. Prepare\n\nthe report\n2. ```\n   ```", separator: "\n\n"},
		{name: "first marker needs a separator", body: "1.Prepare\n2. ```\n   ```", separator: "\n\n"},
		{name: "sibling marker needs a separator", body: "1. Prepare\n2.```\n   ```", separator: "\n\n"},
		{name: "sibling marker after lazy decimal needs a separator", body: "1. Prepare\n3.14 is the estimate\n2.```\n   ```", separator: "\n\n"},
		{name: "dedented prose clears nested list context", body: "- 1. Prepare\nExample\n  2. ```\n  ```", separator: "\n\n"},
		{name: "thematic break is not a list before top-level code", body: "- - -\n  ```", separator: "\n\n"},
		{name: "trailer after thematic break and closed fence", body: "- - -\n  ```\n  ```", separator: "\n\n", accepted: true},
		{name: "dedented top-level example after numbered sibling", body: "1. Prepare\n2. ```\n   example\n```", separator: "\n\n"},
		{name: "missing blank separator", body: "- ```\n  example\n  ```", separator: "\n", invalid: true},
		{name: "version followed by a sibling fence still needs a blank separator", body: "1. Prepare\n2.1 release\n2. ```\n   example\n   ```", separator: "\n", invalid: true},
		{name: "blank lines do not dedent code", body: "- ```\n  example", separator: "\n\n  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.body + tc.separator + marker
			body, files, invalid := Trailer(reply, 1)
			assert.Equal(t, tc.invalid, invalid)
			switch {
			case tc.accepted:
				assert.Equal(t, tc.body, body)
				assert.Equal(t, []Directive{{Kind: "document", Path: "work/report.pdf"}}, files)
			case tc.invalid:
				assert.Equal(t, tc.body, body)
				assert.Empty(t, files)
			default:
				assert.Equal(t, reply, body)
				assert.Empty(t, files)
			}
		})
	}
}

func TestTrailerAfterNumberedListFenceRespectsFileLimit(t *testing.T) {
	const body = "1. Prepare\n2. ```go\n   handlers[i](ctx)\n   ```"
	const first = Marker + ` {"kind":"document","path":"work/report.pdf"} -->`
	const second = Marker + ` {"kind":"document","path":"work/appendix.pdf"} -->`
	reply := body + "\n\n" + first + "\n" + second

	text, files, invalid := Trailer(reply, 1)
	assert.True(t, invalid)
	assert.Equal(t, body, text)
	assert.Empty(t, files)

	text, files, invalid = Trailer(reply, 0)
	assert.False(t, invalid)
	assert.Equal(t, body, text)
	assert.Equal(t, []Directive{
		{Kind: "document", Path: "work/report.pdf"},
		{Kind: "document", Path: "work/appendix.pdf"},
	}, files)
}
