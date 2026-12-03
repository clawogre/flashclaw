// Package redact scrubs credentials from diagnostic and trace text.
package redact

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const redacted = "[REDACTED]"

// Scrubber replaces known credential values and recognizable credential patterns.
type Scrubber struct{ known *strings.Replacer }

// New prepares a scrubber for the given credential values.
func New(secrets ...string) Scrubber {
	var variants []string
	for _, secret := range secrets {
		if secret != "" {
			quoted, _ := json.Marshal(secret)
			variants = append(variants, secret, url.QueryEscape(secret), url.PathEscape(secret), string(quoted[1:len(quoted)-1]))
			if len(secret) >= 8 {
				variants = append(variants, base64.StdEncoding.EncodeToString([]byte(secret)), base64.URLEncoding.EncodeToString([]byte(secret)),
					base64.RawStdEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret)))
			}
		}
	}
	slices.SortFunc(variants, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(variants))
	for _, variant := range variants {
		pairs = append(pairs, variant, redacted)
	}
	return Scrubber{known: strings.NewReplacer(pairs...)}
}

// Match credential assignments even in unstructured text and truncated tool
// arguments. Fully formed nested JSON is also scrubbed by key.
var credentialPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`(?i)\b(?:bearer[ \t]+[a-z0-9._~+/=-]+|basic[ \t]+[a-z0-9+/]{8,}={0,2})`), redacted},
	{regexp.MustCompile(`\b[0-9]{6,}:[a-zA-Z0-9_-]{20,}`), redacted},
	{regexp.MustCompile(`(?i)\bdata:[^\s,;]+;base64,[a-z0-9+/=_-]+`), redacted},
	{regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{8,}(?:\.[a-zA-Z0-9_-]*){0,2}`), redacted},
	{regexp.MustCompile(`(?i)\b(?:sk-|pk-lf-|sess-|rt[_-]|xox[baprs]-|gh[pousr]_|github_pat_)[a-z0-9_-]{3,}`), redacted},
	{regexp.MustCompile(`(?i)(https?://)[^\s/@]+@`), "$1" + redacted + "@"},
}

var credentialAssignment = regexp.MustCompile(`(?i)(\b(?:[a-z0-9]+[_-])*(?:api[_ -]?key|(?:access|refresh|id|oauth|bot|auth|session|bearer)[_ -]?token|token|` +
	`client[_ -]?secret|secret(?:[_ -]?(?:access[_ -]?)?key)?|(?:private|public)[_ -]?key|password|passwd|authorization|` +
	`set[_-]?cookie|cookie|code[_ -]?verifier|authorization[_ -]?code|device[_ -]?auth[_ -]?id|user[_ -]?code|chatgpt[_ -]?account[_ -]?id|encrypted[_ -]?content)\\*["']?[ \t]*[:=][ \t]*)` +
	`(?:"(?:\\.|[^"\\\r\n])*(?:"|$)|\\+"[^\r\n]*?(?:\\+"|$)|'[^'\r\n]*(?:'|$)|\[REDACTED\]|[^,\s&;}\]]+)`)

var keyNormalizer = strings.NewReplacer("_", "", "-", "", " ", "", ".", "")

// SensitiveKey identifies fields carrying credentials or credential containers.
func SensitiveKey(key string) bool {
	key = keyNormalizer.Replace(strings.ToLower(key))
	switch key {
	case "authorization", "proxyauthorization", "headers", "httpheaders", "requestheaders", "responseheaders",
		"cookie", "cookies", "setcookie", "auth", "credentials", "secret", "password", "passwd", "privatekey",
		"encryptedcontent", "reasoningencryptedcontent", "codeverifier", "authorizationcode", "deviceauthid", "usercode", "chatgptaccountid":
		return true
	}
	return strings.HasSuffix(key, "apikey") || strings.HasSuffix(key, "secret") || strings.HasSuffix(key, "secretkey") ||
		strings.HasSuffix(key, "publickey") || strings.HasSuffix(key, "token")
}

// Text removes credentials from text.
func (s Scrubber) Text(value string) string {
	if s.known != nil {
		value = s.known.Replace(value)
	}
	for _, rule := range credentialPatterns {
		value = rule.pattern.ReplaceAllString(value, rule.replacement)
	}
	return credentialAssignment.ReplaceAllStringFunc(value, func(match string) string {
		prefix := credentialAssignment.FindStringSubmatch(match)[1]
		secret := match[len(prefix):]
		if strings.HasPrefix(secret, `"`) {
			return prefix + `"` + redacted + `"`
		}
		if strings.HasPrefix(secret, "'") {
			return prefix + "'" + redacted + "'"
		}
		return prefix + redacted
	})
}

type secretsKey struct{}

type contextScrubber struct {
	secrets  []string
	scrubber Scrubber
}

// WithSecrets adds credentials to the diagnostics context independently of tracing.
func WithSecrets(ctx context.Context, secrets ...string) context.Context {
	previous, _ := ctx.Value(secretsKey{}).(contextScrubber)
	all := append(slices.Clone(previous.secrets), secrets...)
	return context.WithValue(ctx, secretsKey{}, contextScrubber{all, New(all...)})
}

// Text scrubs text using the credentials associated with ctx and the shared patterns.
func Text(ctx context.Context, value string) string {
	current, _ := ctx.Value(secretsKey{}).(contextScrubber)
	return current.scrubber.Text(value)
}

type scrubbedError struct {
	cause error
	text  string
}

func (e scrubbedError) Error() string { return e.text }
func (e scrubbedError) Unwrap() error { return e.cause }

// Error scrubs an error for display while retaining its cause.
func Error(ctx context.Context, err error) error {
	original := err.Error()
	if clean := Text(ctx, original); clean != original {
		return scrubbedError{cause: err, text: clean}
	}
	return err
}
