package tools

import (
	"bytes"
	"unicode/utf8"
)

const (
	maxShellLineRunes = 200
	// Leave room for partial encodings at both ends of the retained suffix.
	maxShellLineBytes = utf8.UTFMax * (maxShellLineRunes + 2)
)

type shellLineTail struct {
	bytes   []byte
	clipped bool
}

func (t *shellLineTail) append(p []byte) {
	if t.bytes == nil {
		t.bytes = make([]byte, 0, maxShellLineBytes)
	}
	if len(p) >= maxShellLineBytes {
		t.clipped = t.clipped || len(t.bytes) != 0 || len(p) > maxShellLineBytes
		t.bytes = append(t.bytes[:0], p[len(p)-maxShellLineBytes:]...)
		return
	}
	if drop := len(t.bytes) + len(p) - maxShellLineBytes; drop > 0 {
		t.clipped = true
		t.bytes = t.bytes[:copy(t.bytes, t.bytes[drop:])]
	}
	t.bytes = append(t.bytes, p...)
}

func (t shellLineTail) text(live bool) string {
	p := t.bytes
	if t.clipped {
		// A suffix can start in the middle of one UTF-8 code point.
		for range min(len(p), utf8.UTFMax-1) {
			if utf8.RuneStart(p[0]) {
				break
			}
			p = p[1:]
		}
	}
	if live {
		// Leave a code point split across pipe reads pending until it arrives.
		for i := len(p) - 1; i >= max(0, len(p)-utf8.UTFMax); i-- {
			if utf8.RuneStart(p[i]) {
				if !utf8.FullRune(p[i:]) {
					p = p[:i]
				}
				break
			}
		}
	}
	runes := []rune(string(p))
	if len(runes) > maxShellLineRunes {
		return "…" + string(runes[len(runes)-(maxShellLineRunes-1):])
	}
	return string(runes)
}

// shellLastLine keeps only the current line and the previous nonempty line.
// Treat both CR and LF as boundaries; the empty part of CRLF is ignored.
type shellLastLine struct {
	current, last shellLineTail
}

func (l *shellLastLine) write(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			l.current.append(p)
			return
		}
		if i > 0 {
			l.current.append(p[:i])
		}
		if len(l.current.bytes) > 0 {
			l.current, l.last = l.last, l.current
			l.current.bytes = l.current.bytes[:0]
			l.current.clipped = false
		}
		p = p[i+1:]
	}
}

func (l *shellLastLine) snapshot() *string {
	if text := l.current.text(true); text != "" {
		return &text
	}
	if text := l.last.text(false); text != "" {
		return &text
	}
	return nil
}
