// Package generatedid allocates typed application IDs. They are not credentials.
package generatedid

import (
	"encoding/base64"
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type Kind string

// Published prefixes are reserved even after an object type is retired.
const (
	Job             Kind = "job"
	Turn            Kind = "trn"
	Trace           Kind = "trc"
	Span            Kind = "spn"
	Debug           Kind = "dbg"
	Question        Kind = "ask"
	Menu            Kind = "mnu"
	Session         Kind = "ses"
	AttachmentBatch Kind = "atb"
	Request         Kind = "req"
	Summary         Kind = "sum"
	ImportBatch     Kind = "imp"
	TempFile        Kind = "tmp"

	bodyPattern = `[A-Za-z0-9_-]{16}`
	JobPattern  = `^(` + string(Job) + `_` + bodyPattern + `|[A-Z2-7]{26,})$`
)

var (
	bodyRE = regexp.MustCompile(`^` + bodyPattern + `$`)
	jobRE  = regexp.MustCompile(JobPattern)
)

// New encodes the official driver's 12 raw ObjectID bytes as unpadded Base64URL.
func New(kind Kind) string { return encode(kind, bson.NewObjectID()) }

// NewTraceID returns the binary representation of a newly allocated trace ID:
// its four-byte type tag followed by all twelve raw ObjectID bytes. It never
// re-encodes an application turn ID or truncates an ObjectID.
func NewTraceID() [16]byte {
	var wire [16]byte
	offset := copy(wire[:], string(Trace)+"_")
	object := bson.NewObjectID()
	copy(wire[offset:], object[:])
	return wire
}

// NewSpanID allocates a fresh ObjectID for each span, including the root.
func NewSpanID() [8]byte {
	return spanID(bson.NewObjectID())
}

func spanID(object bson.ObjectID) (wire [8]byte) {
	// The tag guarantees a non-zero ID. Drop the timestamp and the first
	// four process bytes; retain the last process byte and full counter.
	copy(wire[:4], string(Span)+"_")
	copy(wire[4:], object[8:])
	return wire
}

func encode(kind Kind, id bson.ObjectID) string {
	return string(kind) + "_" + base64.RawURLEncoding.EncodeToString(id[:])
}

// Valid reports whether id is a new-format ID for kind.
func Valid(kind Kind, id string) bool {
	prefix, body, ok := strings.Cut(id, "_")
	return ok && prefix == string(kind) && bodyRE.MatchString(body)
}

// ValidJob also accepts the original Base32 wire format for persisted shell jobs.
func ValidJob(id string) bool { return jobRE.MatchString(id) }
