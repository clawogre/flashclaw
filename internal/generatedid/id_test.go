package generatedid

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestObjectIDWireFormat(t *testing.T) {
	const sample = "job_UH8fd7z-b_eZQ5AU"
	raw, err := base64.RawURLEncoding.DecodeString(sample[4:])
	require.NoError(t, err)
	id, err := bson.ObjectIDFromHex("507f1f77bcfe6ff799439014")
	require.NoError(t, err)
	require.Equal(t, id[:], raw)
	require.Equal(t, sample, encode(Job, id))
	prefixes := map[Kind]bool{}
	for _, kind := range []Kind{Job, Turn, Trace, Span, Debug, Question, Menu, Session, AttachmentBatch, Request, Summary, ImportBatch, TempFile} {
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

func TestSpanIDLayout(t *testing.T) {
	object := bson.ObjectID{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	require.Equal(t, [8]byte{'s', 'p', 'n', '_', 8, 9, 10, 11}, spanID(object))
	require.NotEqual(t, [8]byte{}, NewSpanID())
	require.NotEqual(t, NewSpanID(), NewSpanID())
}
