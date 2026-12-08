package model

import (
	"bufio"
	"bytes"
	"io"
)

// NewInferenceLines preserves bounded scanning for chat and accepts arbitrarily
// long lines in successful memory streams, including final events with full text.
func NewInferenceLines(body io.Reader, initial, limit int, unbounded bool) interface {
	Scan() bool
	Bytes() []byte
	Err() error
} {
	if unbounded {
		return &inferenceLines{reader: bufio.NewReaderSize(body, initial)}
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, initial), limit)
	return scanner
}

type inferenceLines struct {
	reader *bufio.Reader
	line   []byte
	err    error
}

func (s *inferenceLines) Scan() bool {
	if s.err != nil {
		return false
	}
	line, err := s.reader.ReadBytes('\n')
	s.err = err
	s.line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	return len(line) != 0
}

func (s *inferenceLines) Bytes() []byte { return s.line }

func (s *inferenceLines) Err() error {
	if s.err == io.EOF {
		return nil
	}
	return s.err
}
