// Package vision validates, stores, and resolves model image input.
package vision

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

var (
	ErrInvalidImage = errors.New("invalid image")
	ErrImageLimit   = errors.New("image exceeds the input size or pixel limit")
)

// Image contains a validated still image. Its byte representation
// is intentionally not exposed through JSON or stored conversation messages.
// The zero value has no data URL.
type Image struct {
	mediaType     string
	data          []byte
	width, height int
}

// Format keeps diagnostic formatting from exposing the internal image bytes.
func (Image) Format(w fmt.State, _ rune) { _, _ = io.WriteString(w, "[vision image omitted]") }

// Valid reports whether the image contains validated image data.
func (i Image) Valid() bool { return len(i.data) != 0 }

// Dimensions returns the encoded raster dimensions, or zeroes for an empty image.
func (i Image) Dimensions() (width, height int) { return i.width, i.height }

// ModelImage carries the already-read raster dimensions alongside a wire-ready URL.
type ModelImage struct {
	url           string
	width, height int
}

// ForModel prepares the image for a native model content part.
func (i Image) ForModel() ModelImage {
	return ModelImage{url: i.DataURL(), width: i.width, height: i.height}
}

// DataURL returns the encoded image for request serialization.
func (i ModelImage) DataURL() string { return i.url }

// Dimensions returns the width and height of the encoded raster.
func (i ModelImage) Dimensions() (width, height int) { return i.width, i.height }

func (ModelImage) Format(w fmt.State, _ rune) { _, _ = io.WriteString(w, "[vision image omitted]") }

// DataURL is intended only for an opted-in model request, not persistence or
// diagnostic capture. The zero value returns the empty string.
func (i Image) DataURL() string {
	if !i.Valid() {
		return ""
	}
	return "data:" + i.mediaType + ";base64," + base64.StdEncoding.EncodeToString(i.data)
}
