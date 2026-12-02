// Package vision validates and normalizes in-memory model image input.
package vision

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
)

const (
	// MaxSourceBytes bounds the original image before decoding.
	MaxSourceBytes = 8 << 20
	maxImageBytes  = 512 << 10
	maxSide        = 4096
	maxPixels      = 4 << 20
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

// Read bounds the source stream before decoding, checks declared dimensions
// before allocating pixels, and re-encodes the decoded image. It does not copy
// source metadata, trailing bytes, or an original URL into the result.
func Read(src io.Reader) (Image, error) {
	data, err := io.ReadAll(io.LimitReader(src, MaxSourceBytes+1))
	if err != nil {
		return Image{}, ErrInvalidImage
	}
	if len(data) > MaxSourceBytes {
		return Image{}, ErrImageLimit
	}
	var (
		mediaType string
		config    func(io.Reader) (image.Config, error)
		decode    func(io.Reader) (image.Image, error)
		encode    func(io.Writer, image.Image) error
	)
	switch {
	case bytes.HasPrefix(data, []byte("\xff\xd8")):
		mediaType, config, decode = "image/jpeg", jpeg.DecodeConfig, jpeg.Decode
		encode = func(w io.Writer, img image.Image) error {
			return jpeg.Encode(w, img, &jpeg.Options{Quality: 85})
		}
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		mediaType, config, decode, encode = "image/png", png.DecodeConfig, png.Decode, png.Encode
	default:
		return Image{}, ErrInvalidImage
	}
	cfg, err := config(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return Image{}, ErrInvalidImage
	}
	if cfg.Width > maxSide || cfg.Height > maxSide || cfg.Width*cfg.Height > maxPixels {
		return Image{}, ErrImageLimit
	}
	img, err := decode(bytes.NewReader(data))
	if err != nil || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return Image{}, ErrInvalidImage
	}
	if mediaType == "image/png" {
		img = normalizePNG(img)
	}
	var out boundedBuffer
	if err := encode(&out, img); err != nil {
		if out.exceeded {
			return Image{}, ErrImageLimit
		}
		return Image{}, ErrInvalidImage
	}
	return Image{mediaType: mediaType, data: out.buf.Bytes(), width: img.Bounds().Dx(), height: img.Bounds().Dy()}, nil
}

// Format keeps diagnostic formatting from exposing the internal image bytes.
func (Image) Format(w fmt.State, _ rune) { _, _ = io.WriteString(w, "[vision image omitted]") }

// Expanding indexed PNGs drops unused palette entries. Clear invisible RGB
// samples as well, without changing visible pixels or downsampling 16-bit PNGs.
func normalizePNG(img image.Image) image.Image {
	if indexed, ok := img.(*image.Paletted); ok {
		raster := image.NewNRGBA(indexed.Bounds())
		draw.Draw(raster, raster.Bounds(), indexed, indexed.Bounds().Min, draw.Src)
		img = raster
	}
	switch img := img.(type) {
	case *image.NRGBA:
		for n := 0; n+4 <= len(img.Pix); n += 4 {
			if img.Pix[n+3] == 0 {
				clear(img.Pix[n : n+3])
			}
		}
	case *image.NRGBA64:
		for n := 0; n+8 <= len(img.Pix); n += 8 {
			if img.Pix[n+6] == 0 && img.Pix[n+7] == 0 {
				clear(img.Pix[n : n+6])
			}
		}
	}
	return img
}

// Valid reports whether the image has been normalized successfully.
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

type boundedBuffer struct {
	buf      bytes.Buffer
	exceeded bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > maxImageBytes-b.buf.Len() {
		b.exceeded = true
		return 0, ErrImageLimit
	}
	return b.buf.Write(p)
}
