package generatedid

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObjectIDWireFormat(t *testing.T) {
	const sample = "job_UH8fd7z-b_eZQ5AU"
	raw, err := base64.RawURLEncoding.DecodeString(sample[4:])
	require.NoError(t, err)
	require.Equal(t, "507f1f77bcfe6ff799439014", hex.EncodeToString(raw))
	require.Equal(t, sample, encode(Job, 0x507f1f77, [5]byte{0xbc, 0xfe, 0x6f, 0xf7, 0x99}, 0xff439014))
	prefixes := map[Kind]bool{}
	for _, kind := range []Kind{Job, Turn, Debug, Question, Menu, Route, AttachmentBatch} {
		require.Regexp(t, `^[a-z]{3}$`, string(kind))
		require.False(t, prefixes[kind])
		prefixes[kind] = true
		id := New(kind)
		require.Len(t, id, 20)
		require.True(t, Valid(kind, id))
		require.Equal(t, kind == Job, ValidJob(id))
		require.NotEqual(t, id, New(kind))
	}
	require.True(t, Valid(Job, sample))
	lower := strings.ToLower(sample)
	require.True(t, Valid(Job, lower))
	lowerRaw, err := base64.RawURLEncoding.DecodeString(lower[4:])
	require.NoError(t, err)
	require.NotEqual(t, raw, lowerRaw)
	for _, id := range []string{"JOB_" + sample[4:], sample + "=", sample[:19], sample[:19] + "%", sample + "\n", "ask_" + sample[4:]} {
		require.False(t, ValidJob(id), id)
	}
	require.True(t, ValidJob(strings.Repeat("A", 26)))
	require.True(t, ValidJob(strings.Repeat("Z", 27)))
	require.False(t, ValidJob(strings.Repeat("a", 26)))
}
