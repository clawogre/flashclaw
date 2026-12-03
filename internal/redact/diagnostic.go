package redact

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
)

// Diagnostic scrubs credentials while preserving the layout and unknown fields
// of complete JSON. Other provider responses are treated as plain text.
func Diagnostic(ctx context.Context, value string) string {
	current, _ := ctx.Value(secretsKey{}).(contextScrubber)
	return current.scrubber.diagnostic(value, 0)
}

func (s Scrubber) diagnostic(value string, depth int) string {
	if !json.Valid([]byte(value)) {
		return s.Text(value)
	}
	if depth >= 64 {
		return `"[REDACTED]"`
	}
	d := jsontext.NewDecoder(strings.NewReader(value), jsontext.AllowDuplicateNames(true))
	var out strings.Builder
	last := 0
	replace := func(end int, raw, clean string) {
		start := end - len(raw)
		out.WriteString(value[last:start])
		out.WriteString(clean)
		last = end
	}
	var walk func(int) error
	walk = func(level int) error {
		kind := d.PeekKind()
		if level+depth >= 64 || kind != '{' && kind != '[' {
			raw, err := d.ReadValue()
			if err != nil {
				return err
			}
			var clean string
			if kind == '"' {
				var decoded string
				if err := json.Unmarshal(raw, &decoded); err != nil {
					return err
				}
				if text := s.diagnostic(decoded, depth+level+1); text != decoded {
					b, _ := json.Marshal(text)
					clean = string(b)
				} else {
					clean = string(raw)
				}
			} else {
				clean = s.Text(string(raw))
			}
			if level+depth >= 64 || !json.Valid([]byte(clean)) {
				clean = `"[REDACTED]"`
			}
			if clean != string(raw) {
				replace(int(d.InputOffset()), string(raw), clean)
			}
			return nil
		}
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		for d.PeekKind() != '}' && d.PeekKind() != ']' {
			if kind == '{' {
				raw, err := d.ReadValue()
				if err != nil {
					return err
				}
				var key string
				if err := json.Unmarshal(raw, &key); err != nil {
					return err
				}
				clean := s.Text(key)
				if clean != key {
					b, _ := json.Marshal(clean)
					replace(int(d.InputOffset()), string(raw), string(b))
				}
				if SensitiveKey(key) || clean != key {
					raw, err := d.ReadValue()
					if err != nil {
						return err
					}
					replace(int(d.InputOffset()), string(raw), `"[REDACTED]"`)
					continue
				}
			}
			if err := walk(level + 1); err != nil {
				return err
			}
		}
		_, err := d.ReadToken()
		return err
	}
	if err := walk(0); err != nil {
		return `"[REDACTED]"`
	}
	out.WriteString(value[last:])
	return out.String()
}
