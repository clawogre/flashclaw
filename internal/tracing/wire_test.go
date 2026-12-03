package tracing

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeWireBodyRoundTrip(t *testing.T) {
	noise := make([]byte, 64<<10)
	_, _ = rand.NewChaCha8([32]byte{5}).Read(noise)
	first := base64.StdEncoding.EncodeToString(noise[:len(noise)/2])
	second := base64.StdEncoding.EncodeToString(noise[len(noise)/2:])
	multipart := fmt.Appendf(nil, " {\r\n  \"content\": [{\"type\":\"text\",\"text\":\"图像 🧪\"}, "+
		"{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,%s\"}, "+
		"{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,%s\"}]\r\n}\t ", first, second)
	for _, fixture := range []struct {
		name string
		body []byte
	}{
		{"UTF-8 and whitespace", []byte(" \t{\"description\":\"图像 🧪\"}\r\n ")},
		{"noisy multipart vision JSON", multipart},
		{"binary", []byte{0xff, 0x00, 0xfe, '\r', '\n'}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			field, fits := encodeWireBody(fixture.body)
			require.True(t, fits)
			compressed, err := base64.StdEncoding.DecodeString(field)
			require.NoError(t, err)
			reader, err := gzip.NewReader(bytes.NewReader(compressed))
			require.NoError(t, err)
			defer reader.Close()
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			assert.Equal(t, fixture.body, body)
		})
	}
	field, fits := encodeWireBody(multipart)
	require.True(t, fits)
	assert.Less(t, len(field), base64.StdEncoding.EncodedLen(len(multipart)))
}
