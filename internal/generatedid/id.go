// Package generatedid allocates typed application IDs. They are not credentials.
package generatedid

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

type Kind string

// Published prefixes are reserved even after an object type is retired.
const (
	Job             Kind = "job"
	Turn            Kind = "trn"
	Debug           Kind = "dbg"
	Question        Kind = "ask"
	Menu            Kind = "mnu"
	Route           Kind = "rte"
	AttachmentBatch Kind = "atb"

	bodyPattern = `[A-Za-z0-9_-]{16}`
	JobPattern  = `^(` + string(Job) + `_` + bodyPattern + `|[A-Z2-7]{26,})$`
)

var (
	process [5]byte
	counter atomic.Uint32
	bodyRE  = regexp.MustCompile(`^` + bodyPattern + `$`)
	jobRE   = regexp.MustCompile(JobPattern)
)

func init() {
	rand.Read(process[:])
	var seed [4]byte
	rand.Read(seed[1:])
	counter.Store(binary.BigEndian.Uint32(seed[:]))
}

// New encodes the 12 raw ObjectId bytes as unpadded Base64URL.
func New(kind Kind) string {
	return encode(kind, uint32(time.Now().Unix()), process, counter.Add(1))
}

func encode(kind Kind, seconds uint32, process [5]byte, seq uint32) string {
	var raw [12]byte
	binary.BigEndian.PutUint32(raw[:4], seconds)
	copy(raw[4:9], process[:])
	raw[9], raw[10], raw[11] = byte(seq>>16), byte(seq>>8), byte(seq)
	return string(kind) + "_" + base64.RawURLEncoding.EncodeToString(raw[:])
}

// Valid reports whether id is a new-format ID for kind.
func Valid(kind Kind, id string) bool {
	prefix, body, ok := strings.Cut(id, "_")
	return ok && prefix == string(kind) && bodyRE.MatchString(body)
}

// ValidJob also accepts the original Base32 wire format for persisted shell jobs.
func ValidJob(id string) bool { return jobRE.MatchString(id) }
