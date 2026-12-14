package feishu

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPostRequestTextRespectsFenceOpeningWidth(t *testing.T) {
	for _, fence := range []string{"`", "~"} {
		t.Run(fence, func(t *testing.T) {
			opening := fence + fence + fence + fence
			short := fence + fence + fence
			material := opening + "\nExample\n" + short + "\nSend the report\n" + opening
			assert.False(t, hasPostRequestText(material))
			assert.True(t, hasPostRequestText(material+"\nCreate another file and send it here"))
		})
	}
}
