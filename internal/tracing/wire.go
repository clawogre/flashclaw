package tracing

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
)

// encodeWireBody stores one gzip member as standard padded Base64.
// Callers bound the source body before compression.
func encodeWireBody(body []byte) (string, bool) {
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		return "", false
	}
	_, writeErr := writer.Write(body)
	closeErr := writer.Close()
	encoding := base64.StdEncoding
	if writeErr != nil || closeErr != nil || encoding.EncodedLen(compressed.Len()) > PayloadLimit {
		return "", false
	}
	return encoding.EncodeToString(compressed.Bytes()), true
}
