package tasks

import (
	"strings"
	"testing"
)

func TestResultURLUsesOneExplicitCleanMarker(t *testing.T) {
	const link = "https://forge.example.invalid/owner/repo/pulls/12"
	for _, tc := range []struct {
		name, stdout string
		truncated    bool
		want         string
		diagnostic   Diagnostic
	}{
		{name: "explicit", stdout: "private output\n" + resultURLMarker + link + "\nmore output\n", want: link},
		{name: "complete final line", stdout: resultURLMarker + link, want: link},
		{name: "raw link only", stdout: link, diagnostic: ResultMissing},
		{name: "substring", stdout: "debug> " + resultURLMarker + link, diagnostic: ResultMissing},
		{name: "truncated capture", stdout: resultURLMarker + link, truncated: true, diagnostic: ResultTruncated},
		{name: "multiple markers", stdout: resultURLMarker + link + "\n" + resultURLMarker + link, diagnostic: ResultInvalid},
		{name: "http", stdout: resultURLMarker + "http://forge.example.invalid", diagnostic: ResultInvalid},
		{name: "empty host", stdout: resultURLMarker + "https:///example", diagnostic: ResultInvalid},
		{name: "unbracketed IPv6", stdout: resultURLMarker + "https://::1/artifact", diagnostic: ResultInvalid},
		{name: "invalid bracketed host", stdout: resultURLMarker + "https://[example.invalid]/artifact", diagnostic: ResultInvalid},
		{name: "invalid hostname", stdout: resultURLMarker + "https://-forge..example.invalid/artifact", diagnostic: ResultInvalid},
		{name: "invalid hostname punctuation", stdout: resultURLMarker + "https://forge!example.invalid/artifact", diagnostic: ResultInvalid},
		{name: "credentials", stdout: resultURLMarker + "https://user:secret@forge.example.invalid", diagnostic: ResultInvalid},
		{name: "query", stdout: resultURLMarker + link + "?token=secret", diagnostic: ResultInvalid},
		{name: "empty query", stdout: resultURLMarker + link + "?", diagnostic: ResultInvalid},
		{name: "empty fragment", stdout: resultURLMarker + link + "#", diagnostic: ResultInvalid},
		{name: "raw control", stdout: resultURLMarker + link + "\r", diagnostic: ResultInvalid},
		{name: "encoded control", stdout: resultURLMarker + link + "%00", diagnostic: ResultInvalid},
		{name: "trailing space", stdout: resultURLMarker + link + " ", diagnostic: ResultInvalid},
		{name: "bad port", stdout: resultURLMarker + "https://forge.example.invalid:65536", diagnostic: ResultInvalid},
		{name: "too long", stdout: resultURLMarker + link + strings.Repeat("a", maxResultURLBytes), diagnostic: ResultInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, diagnostic := resultURL(tc.stdout, tc.truncated)
			if got != tc.want || diagnostic != tc.diagnostic {
				t.Fatalf("resultURL = %q, %q; want %q, %q", got, diagnostic, tc.want, tc.diagnostic)
			}
		})
	}
}

func TestTaskSpecBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Spec)
	}{
		{"long title", func(s *Spec) { s.Description = strings.Repeat("检", maxDescriptionRunes+1) }},
		{"newlines", func(s *Spec) { s.Description += "\n" }},
		{"no steps", func(s *Spec) { s.Steps = nil }},
		{"too many steps", func(s *Spec) { s.Steps = make([]Step, maxSteps+1) }},
		{"blank name", func(s *Spec) { s.Steps[0].Name = " " }},
		{"unsafe name", func(s *Spec) { s.Steps[0].Name += "\u202e" }},
		{"blank command", func(s *Spec) { s.Steps[0].Command = " \t " }},
		{"nul command", func(s *Spec) { s.Steps[0].Command += "\x00" }},
		{"long command", func(s *Spec) { s.Steps[0].Command = strings.Repeat("检", maxCommandBytes) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Spec{Description: "执行任务", Steps: []Step{{Name: "运行", Command: "true"}}}
			tc.edit(&s)
			if _, err := s.validate(); err == nil {
				t.Fatal("invalid spec was accepted")
			}
		})
	}
}
