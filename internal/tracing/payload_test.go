package tracing

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStreamPreview(t *testing.T) {
	raw := []byte(`{ "headers": {"Authorization":"Bearer synthetic-fixture"}, "sk-fixture-key":9007199254740993, "arguments":"{  \"api_key\": \"opaque-fixture\"  }", "encrypted_content":"fixture" }`)
	assert.Equal(t, raw, streamPreview(raw))
	for _, invalid := range []string{
		`{"extra":{"api_key":"fixture"},"extra":{"visible":true}}`,
		`{"incomplete":`,
		strings.Repeat("[", maxDepth+1) + "0" + strings.Repeat("]", maxDepth+1),
	} {
		assert.JSONEq(t, "{}", string(streamPreview([]byte(invalid))))
	}
}
