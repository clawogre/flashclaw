package tracing

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	PayloadLimit = 1 << 20
	redacted     = "[REDACTED]"
	maxDepth     = 64
)

type scrubber struct{ known *strings.Replacer }

func newScrubber(secrets []string) scrubber {
	var variants []string
	for _, secret := range secrets {
		if secret != "" {
			variants = append(variants, secret, url.QueryEscape(secret), url.PathEscape(secret))
			if len(secret) >= 8 {
				variants = append(variants, base64.RawStdEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret)))
			}
		}
	}
	slices.SortFunc(variants, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(variants))
	for _, variant := range variants {
		pairs = append(pairs, variant, redacted)
	}
	return scrubber{known: strings.NewReplacer(pairs...)}
}

// Match credential assignments even in unstructured text and truncated tool
// arguments. Fully formed nested JSON is also scrubbed by key.
var credentialPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`(?i)\b(?:bearer[ \t]+[a-z0-9._~+/=-]+|basic[ \t]+[a-z0-9+/]{8,}={0,2})`), redacted},
	{regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{8,}(?:\.[a-zA-Z0-9_-]*){0,2}`), redacted},
	{regexp.MustCompile(`(?i)\b(?:sk-|pk-lf-|sess-|rt[_-]|xox[baprs]-|gh[pousr]_|github_pat_)[a-z0-9_-]{3,}`), redacted},
	{regexp.MustCompile(`(?i)(https?://)[^\s/@]+@`), "$1" + redacted + "@"},
	{regexp.MustCompile(`(?i)(\b(?:[a-z0-9]+[_-])*(?:api[_ -]?key|(?:access|refresh|id|oauth|bot|auth|session|bearer)[_ -]?token|token|` +
		`client[_ -]?secret|secret(?:[_ -]?(?:access[_ -]?)?key)?|(?:private|public)[_ -]?key|password|passwd|authorization|` +
		`set[_-]?cookie|cookie|code[_ -]?verifier)\\*["']?[ \t]*[:=][ \t]*)` +
		`(?:"(?:\\.|[^"\\\r\n])*(?:"|$)|\\+"[^\r\n]*?(?:\\+"|$)|'[^'\r\n]*(?:'|$)|\[REDACTED\]|[^,\s&;}\]]+)`), "$1" + redacted},
}

var keyNormalizer = strings.NewReplacer("_", "", "-", "", " ", "", ".", "")

func (s scrubber) text(value string) string {
	value = s.known.Replace(value)
	for _, rule := range credentialPatterns {
		value = rule.pattern.ReplaceAllString(value, rule.replacement)
	}
	return value
}

func sensitiveKey(key string) bool {
	key = keyNormalizer.Replace(strings.ToLower(key))
	switch key {
	case "authorization", "proxyauthorization", "headers", "httpheaders", "requestheaders", "responseheaders",
		"cookie", "cookies", "setcookie", "auth", "credentials", "secret", "password", "passwd", "privatekey",
		"encryptedcontent", "codeverifier", "authorizationcode", "deviceauthid", "usercode", "chatgptaccountid":
		return true
	}
	return strings.HasSuffix(key, "apikey") || strings.HasSuffix(key, "secret") || strings.HasSuffix(key, "secretkey") ||
		strings.HasSuffix(key, "publickey") || strings.HasSuffix(key, "token")
}

func parseJSON(body []byte) (any, bool) {
	if !json.Valid(body) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var value any
	err := d.Decode(&value)
	return value, err == nil
}

func (s scrubber) value(value any, depth int, changed *bool) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("payload nesting exceeds %d", maxDepth)
	}
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if sensitiveKey(key) {
				delete(v, key)
				*changed = true
				continue
			}
			item, err := s.value(item, depth+1, changed)
			if err != nil {
				return nil, err
			}
			cleanKey := s.text(key)
			if cleanKey != key {
				delete(v, key)
				*changed = true
				// Credential-bearing field names also make their values unsafe.
				continue
			}
			v[key] = item
		}
	case []any:
		for i, item := range v {
			clean, err := s.value(item, depth+1, changed)
			if err != nil {
				return nil, err
			}
			v[i] = clean
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" && strings.ContainsRune("{[\"", rune(trimmed[0])) {
			if nested, ok := parseJSON([]byte(trimmed)); ok {
				var nestedChanged bool
				clean, err := s.value(nested, depth+1, &nestedChanged)
				if err != nil {
					return nil, err
				}
				if !nestedChanged && jsontext.Value(trimmed).IsValid() {
					return v, nil
				}
				*changed = true
				b, err := json.Marshal(clean)
				if err != nil {
					return nil, err
				}
				return string(b), nil
			}
		}
		clean := s.text(v)
		*changed = *changed || clean != v
		return clean, nil
	case json.Number:
		if s.known.Replace(string(v)) != string(v) {
			*changed = true
			return redacted, nil
		}
	}
	return value, nil
}

func (s scrubber) payload(body []byte, limit int) ([]byte, map[string]any, string) {
	if len(body) > limit {
		return nil, nil, "size_limit"
	}
	// The legacy model decoder accepts duplicate names. A duplicate could
	// conceal a credential from a map-based redactor while remaining on wire.
	if !jsontext.Value(body).IsValid() {
		return nil, nil, "invalid_json"
	}
	value, ok := parseJSON(body)
	if !ok {
		return nil, nil, "invalid_json"
	}
	var changed bool
	value, err := s.value(value, 0, &changed)
	if err != nil {
		return nil, nil, "structure_limit"
	}
	object, _ := value.(map[string]any)
	if !changed {
		return body, object, ""
	}
	clean, err := json.Marshal(value)
	if err != nil || len(clean) > limit {
		return nil, object, "size_limit"
	}
	return clean, object, ""
}
