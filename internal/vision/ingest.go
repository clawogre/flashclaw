package vision

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	_ "image/jpeg" // Register JPEG with image.Decode.
	_ "image/png"  // Register PNG with image.Decode.
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/HugoSmits86/nativewebp"
	"golang.org/x/image/draw"
	webp "golang.org/x/image/webp"
)

const (
	MaxStoredBytes  = 5_000_000
	MaxStoredSide   = 8192
	MaxStoredPixels = 16_000_000

	// These are input-safety ceilings, not the criteria for retaining originals.
	maxIngestBytes  = 32 << 20
	maxDecodeSide   = 32768
	maxDecodePixels = 40_000_000
	maxWebPRetries  = 3
)

var (
	ErrUnsupportedFormat = errors.New("unsupported image format")
	ErrSourceSafetyLimit = errors.New("image exceeds the safe decoding limit")
	ErrWebPDepth         = errors.New("lossless WebP cannot represent this image's 16-bit samples")
)

// WithinStoredLimits checks the current normalization policy for stored image metadata.
func WithinStoredLimits(size, width, height int64) bool {
	return size > 0 && size <= MaxStoredBytes && width > 0 && width <= MaxStoredSide &&
		height > 0 && height <= MaxStoredSide && width*height <= MaxStoredPixels
}

// Metadata describes either the stored image or the first original that
// produced it. Suffix includes the dot and is derived from the file format.
type Metadata struct {
	SHA1   string
	Suffix string
	Size   int64
	Width  int
	Height int
}

func (m Metadata) ID() string { return m.SHA1 + m.Suffix }

func mimeForSuffix(s string) string {
	switch s {
	case ".jpg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	return ""
}

func imageSHA1(body []byte) string {
	sum := sha1.Sum(body) // Content identifier, not an authentication or integrity protocol.
	return hex.EncodeToString(sum[:])
}

func imageMetadata(body []byte, suffix string, w, h int) Metadata {
	return Metadata{SHA1: imageSHA1(body), Suffix: suffix, Size: int64(len(body)), Width: w, Height: h}
}

type preparedImage struct {
	stored   Metadata
	original Metadata
	body     []byte
}

func prepareImage(ctx context.Context, r io.Reader) (preparedImage, error) {
	if err := ctx.Err(); err != nil {
		return preparedImage{}, err
	}
	body, err := io.ReadAll(io.LimitReader(r, maxIngestBytes+1))
	if err != nil {
		return preparedImage{}, fmt.Errorf("read image source: %w", err)
	}
	if len(body) > maxIngestBytes {
		return preparedImage{}, ErrSourceSafetyLimit
	}
	if len(body) >= 12 && string(body[:4]) == "RIFF" && string(body[8:12]) == "WEBP" {
		if animated, err := webpHasAnimation(body); err != nil {
			return preparedImage{}, err
		} else if animated {
			return preparedImage{}, ErrUnsupportedFormat
		}
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		if errors.Is(err, image.ErrFormat) && unsupportedSignature(body) {
			return preparedImage{}, ErrUnsupportedFormat
		}
		return preparedImage{}, ErrInvalidImage
	}
	w, h := cfg.Width, cfg.Height
	if w <= 0 || h <= 0 {
		return preparedImage{}, ErrInvalidImage
	}
	if w > maxDecodeSide || h > maxDecodeSide || int64(w)*int64(h) > maxDecodePixels {
		return preparedImage{}, ErrSourceSafetyLimit
	}
	var suffix string
	var img image.Image
	switch format {
	case "jpeg":
		suffix = ".jpg"
	case "png":
		suffix = ".png"
		if chunk, err := pngHasAnimation(body); err != nil {
			return preparedImage{}, err
		} else if chunk {
			return preparedImage{}, ErrUnsupportedFormat
		}
	case "gif":
		suffix = ".gif"
		// Check the block structure and animation before decoding. DecodeAll
		// on unchecked input could allocate a separate raster for every frame.
		frames, err := gifFrameCount(body)
		if err != nil {
			return preparedImage{}, err
		}
		if frames > 1 {
			return preparedImage{}, ErrUnsupportedFormat
		}
		g, err := gif.DecodeAll(bytes.NewReader(body))
		if err != nil || len(g.Image) != 1 {
			return preparedImage{}, ErrInvalidImage
		}
		img = g.Image[0]
		if img.Bounds() != image.Rect(0, 0, w, h) {
			// Composite a partial single frame onto its logical canvas.
			canvas := image.NewNRGBA(image.Rect(0, 0, w, h))
			if palette, ok := g.Config.ColorModel.(color.Palette); ok && int(g.BackgroundIndex) < len(palette) {
				draw.Draw(canvas, canvas.Bounds(), image.NewUniform(palette[g.BackgroundIndex]), image.Point{}, draw.Src)
			}
			draw.Draw(canvas, img.Bounds(), img, img.Bounds().Min, draw.Over)
			img = canvas
		}
	case "webp":
		suffix = ".webp"
	default:
		return preparedImage{}, ErrUnsupportedFormat
	}
	if img == nil {
		img, _, err = image.Decode(bytes.NewReader(body))
		if err != nil || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
			return preparedImage{}, ErrInvalidImage
		}
	}
	if err := ctx.Err(); err != nil {
		return preparedImage{}, err
	}
	original := imageMetadata(body, suffix, w, h)
	if WithinStoredLimits(int64(len(body)), int64(w), int64(h)) {
		return preparedImage{stored: original, original: original, body: body}, nil
	}
	if format == "jpeg" {
		if orientation := jpegOrientation(body); orientation > 1 {
			img = orientedJPEG{Image: img, orientation: orientation}
		}
	}
	w, h = img.Bounds().Dx(), img.Bounds().Dy()
	scale := min(1.0, float64(MaxStoredSide)/float64(max(w, h)), math.Sqrt(float64(MaxStoredPixels)/float64(w*h)))
	stored, result, err := fitLosslessWebP(ctx, img, scale, func(dst io.Writer, src image.Image) error {
		return nativewebp.Encode(dst, src, nil)
	})
	if err != nil {
		return preparedImage{}, err
	}
	return preparedImage{stored: stored, original: original, body: result}, nil
}

func fitLosslessWebP(ctx context.Context, original image.Image, scale float64, encode func(io.Writer, image.Image) error) (Metadata, []byte, error) {
	// WebP lossless only preserves 8-bit channels. Never silently reduce a
	// 16-bit PNG's bit depth under the lossless policy.
	switch original.(type) {
	case *image.RGBA64, *image.NRGBA64, *image.Gray16:
		return Metadata{}, nil, ErrWebPDepth
	}
	bounds := original.Bounds()
	for attempt := 0; attempt <= maxWebPRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return Metadata{}, nil, err
		}
		w := max(1, int(float64(bounds.Dx())*scale))
		h := max(1, int(float64(bounds.Dy())*scale))
		// Clamping a subpixel narrow side to 1 can only exceed the pixel
		// budget if the other side can exceed MaxStoredPixels, which it can't.
		src := original
		if w != bounds.Dx() || h != bounds.Dy() {
			resized := image.NewNRGBA(image.Rect(0, 0, w, h))
			draw.CatmullRom.Scale(resized, resized.Bounds(), original, bounds, draw.Src, nil)
			src = resized
		}
		var out cappedWebP
		if err := encode(&out, src); err != nil {
			return Metadata{}, nil, fmt.Errorf("encode lossless WebP: %w", err)
		}
		if !out.oversize {
			if err := ctx.Err(); err != nil {
				return Metadata{}, nil, err
			}
			result := out.buf.Bytes()
			// Keep an encoder failure (including malformed output) from becoming
			// a durable image ID.
			cfg, err := webp.DecodeConfig(bytes.NewReader(result))
			if err != nil || cfg.Width != w || cfg.Height != h {
				return Metadata{}, nil, errors.New("invalid lossless WebP output")
			}
			return imageMetadata(result, ".webp", w, h), result, nil
		}
		if w == 1 && h == 1 {
			break
		}
		// Reduce pixel area based on how far over budget the measured encode
		// was. The maximum ratio guarantees a reduction even near the cap.
		ratio := min(0.85, 0.93*math.Sqrt(float64(MaxStoredBytes)/float64(max(out.size, MaxStoredBytes))))
		scale *= ratio
	}
	return Metadata{}, nil, ErrImageLimit
}

type cappedWebP struct {
	buf      bytes.Buffer
	size     int
	oversize bool
}

func (w *cappedWebP) Write(p []byte) (int, error) {
	w.size += len(p)
	if w.size > MaxStoredBytes {
		w.oversize = true
		w.buf.Reset()
		return len(p), nil // Keep counting without retaining oversized bytes.
	}
	return w.buf.Write(p)
}

func unsupportedSignature(body []byte) bool {
	switch http.DetectContentType(body) {
	case "image/bmp", "image/x-icon", "image/tiff", "image/vnd.microsoft.icon", "image/avif":
		return true
	}
	if len(body) >= 12 && string(body[4:8]) == "ftyp" {
		switch string(body[8:12]) {
		case "heic", "heix", "hevc", "hevx", "mif1", "msf1", "avif", "avis":
			return true
		}
	}
	prefix := strings.TrimSpace(string(body[:min(len(body), 1024)]))
	return strings.HasPrefix(prefix, "<svg") || strings.HasPrefix(prefix, "<?xml") && strings.Contains(prefix, "<svg")
}

func pngHasAnimation(body []byte) (bool, error) {
	animated := false
	for p := body[8:]; len(p) >= 12; {
		n := int64(binary.BigEndian.Uint32(p[:4])) + 12
		if n > int64(len(p)) {
			break
		}
		switch string(p[4:8]) {
		case "acTL":
			animated = true
		case "IEND":
			return animated, nil
		}
		p = p[n:]
	}
	return false, ErrInvalidImage
}

func webpHasAnimation(body []byte) (bool, error) {
	if len(body) < 12 {
		return false, ErrInvalidImage
	}
	n := int64(binary.LittleEndian.Uint32(body[4:8])) + 8
	if n < 12 || n > int64(len(body)) {
		return false, ErrInvalidImage
	}
	animated := false
	for p := body[12:n]; len(p) != 0; {
		if len(p) < 8 {
			return false, ErrInvalidImage
		}
		size := int64(binary.LittleEndian.Uint32(p[4:8]))
		next := 8 + size + size%2
		if next > int64(len(p)) {
			return false, ErrInvalidImage
		}
		switch string(p[:4]) {
		case "ANIM", "ANMF":
			animated = true
		case "VP8X":
			animated = animated || (size >= 1 && p[8]&2 != 0)
		}
		p = p[next:]
	}
	return animated, nil
}

func gifFrameCount(body []byte) (int, error) {
	if len(body) < 13 {
		return 0, ErrInvalidImage
	}
	skipPalette := func(p []byte, flag byte) ([]byte, bool) {
		n := 0
		if flag&0x80 != 0 {
			n = 3 << ((flag & 7) + 1)
		}
		if len(p) < n {
			return nil, false
		}
		return p[n:], true
	}
	skipBlocks := func(p []byte) ([]byte, bool) {
		for len(p) > 0 {
			n := int(p[0])
			p = p[1:]
			if n == 0 {
				return p, true
			}
			if len(p) < n {
				break
			}
			p = p[n:]
		}
		return nil, false
	}
	p, ok := skipPalette(body[13:], body[10])
	frames := 0
	for ok && len(p) != 0 {
		switch p[0] {
		case 0x3b:
			if frames > 0 {
				return frames, nil
			}
			return 0, ErrInvalidImage
		case 0x21:
			if len(p) < 2 {
				return 0, ErrInvalidImage
			}
			p, ok = skipBlocks(p[2:])
		case 0x2c:
			if len(p) < 10 {
				return 0, ErrInvalidImage
			}
			p, ok = skipPalette(p[10:], p[9])
			if !ok || len(p) < 1 {
				return 0, ErrInvalidImage
			}
			p, ok = skipBlocks(p[1:])
			frames++
		default:
			return 0, ErrInvalidImage
		}
	}
	return 0, ErrInvalidImage
}
