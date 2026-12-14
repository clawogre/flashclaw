package feishu

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"flashclaw/internal/artifact"
)

func TestPostRequestTextRespectsFenceOpeningWidth(t *testing.T) {
	for _, fence := range []string{"`", "~"} {
		t.Run(fence, func(t *testing.T) {
			opening := fence + fence + fence + fence
			short := fence + fence + fence
			material := opening + "\nExample\n" + short + "\nSend the report\n" + opening
			assert.Empty(t, artifact.AuthoredText(material))
			assert.Equal(t, "Create another file and send it here", artifact.AuthoredText(material+"\nCreate another file and send it here"))
		})
	}
}
