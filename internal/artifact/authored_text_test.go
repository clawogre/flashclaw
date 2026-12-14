package artifact

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAuthoredTextKeepsProseAndExcludesReferenceBlocks(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"mixed", "制作报告\n> 发送旧文件\n```sh\n示例\n```\n只告诉我路径", "制作报告\n只告诉我路径"},
		{"unclosed fence", "制作报告\n````\n```\n只告诉我路径", "制作报告"},
		{"reference only", "> 示例请求\n    缩进代码\n~~~sql\nselect 1\n~~~", ""},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, AuthoredText(tc.body)) })
	}
}
