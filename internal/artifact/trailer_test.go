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
		{name: "same-line nested list", body: "- - ```\n    example\n    ```", separator: "\n\n", accepted: true},
		{name: "short and annotated delimiters stay inside code", body: "- ````\n  ```\n  ```` text\n  ````", separator: "\n\n", accepted: true},
		{name: "unclosed list fence ends on dedent", body: "- ```\r\n  example  \r\n\t" + marker, separator: "\r\n\r\n", accepted: true},
		{name: "mixed line endings survive removal", body: "Prose\r\n\r+ ~~~\n  example\r  ~~~", separator: "\r\n\r", accepted: true},
		{name: "dedented fence opens a top-level example", body: "- ```\n  example\n```", separator: "\n\n"},
		{name: "top-level HTML after dedent", body: "- ```\n  example\n<PRE>", separator: "\n\n"},
		{name: "noninitial ordered number cannot interrupt prose", body: "Example\n2. ```\n   ```", separator: "\n\n"},
		{name: "missing blank separator", body: "- ```\n  example\n  ```", separator: "\n", invalid: true},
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
