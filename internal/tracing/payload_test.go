package tracing

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPayloadScrubsNestedAndTextCredentials(t *testing.T) {
	const known = "synthetic valid&secret"
	body, err := json.Marshal(map[string]any{
		"headers": map[string]string{"X-Any": "header-fixture"},
		"usage":   map[string]int64{"input_tokens": 9007199254740993},
		"unknown": map[string]string{
			"content":    "labeled secret: 'fixture secret value' and visible ending",
			"arguments":  `{"x":["useful",{"ClientSecret":"nested-fixture"}],"q":"visible"}`,
			"unfinished": `{"path":"sample","refresh_token":"partial-fixture`,
			"log":        "GET https://fixture.invalid/?access_token=query-fixture; Authorization: Bearer bearer-fixture",
			"known":      known + " " + url.QueryEscape(known) + " " + base64.StdEncoding.EncodeToString([]byte(known)),
		},
	})
	require.NoError(t, err)
	clean, _, loss := newScrubber([]string{known}).payload(body, PayloadLimit)
	if loss != "" || !json.Valid(clean) {
		t.Fatal("scrubbed payload was not valid JSON")
	}
	for _, forbidden := range []string{
		"header-fixture", "fixture secret value", "nested-fixture", "partial-fixture", "query-fixture", "bearer-fixture",
		known, url.QueryEscape(known), base64.StdEncoding.EncodeToString([]byte(known)),
	} {
		if strings.Contains(string(clean), forbidden) {
			t.Errorf("retained synthetic credential %q", forbidden)
		}
	}
	for _, expected := range []string{"visible ending", "sample", "useful", "9007199254740993"} {
		if !strings.Contains(string(clean), expected) {
			t.Errorf("lost expected value %q", expected)
		}
	}
}

func TestPayloadKeepsUnchangedJSON(t *testing.T) {
	raw := []byte(`{ "arguments": "{  \"lookup\": \"fixture\"  }", "extra": ["snow", 8] }`)
	clean, _, loss := newScrubber(nil).payload(raw, PayloadLimit)
	if string(clean) != string(raw) || loss != "" {
		t.Fatal("trace capture changed wire JSON without any redaction")
	}
}

func TestPayloadRejectsAmbiguousObjects(t *testing.T) {
	raw := []byte(`{"extra":{"api_key":"hidden-fixture"},"extra":{"visible":true}}`)
	clean, _, loss := newScrubber(nil).payload(raw, PayloadLimit)
	if clean != nil || loss != "invalid_json" {
		t.Fatal("duplicate fields could conceal a credential from redaction")
	}
}
