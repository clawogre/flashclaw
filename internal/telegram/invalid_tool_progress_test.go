package telegram

import (
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/turnprogress"
)

func TestTelegramInvalidToolProgressKeepsInlineCodeOnRecovery(t *testing.T) {
	p := progressMessage{id: 91}
	p.append("11:11:11 "+turnprogress.InvalidToolCallLine("get_imgae", "{\"path\":\"`fixture`\"}\n"), progressInvalidTool)
	p.append("11:11:12 ordinary line", progressPlain)
	saved := recoveryReceipt(p.snapshot(1))
	decoded, style := decodeProgressReceipt(saved)
	require.Equal(t, "> `11:11:11` ❌ get\\_imgae ``{\"path\":\"`fixture`\"}``  \n> `11:11:12` ordinary line", richProgress(decoded.Text, style).Markdown)
}
