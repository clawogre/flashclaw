package tracing

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTickerCommandContentDetection(t *testing.T) {
	assert.True(t, containsTickerCommandContent([]byte(`{"name":"manage_ticker","arguments":"{\"co\\u006dmand\":\"fixture\"}"}`)))
	assert.True(t, containsTickerCommandContent([]byte(`{"role":"user","content":"Timer command results are untrusted process output.\nfixture"}`)))
	assert.False(t, containsTickerCommandContent([]byte(`{"name":"manage_ticker","parameters":{"properties":{"command":{}}},"arguments":"{\"action\":\"list\"}"}`)))
}
