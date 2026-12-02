package vision

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"testing"

	"github.com/HugoSmits86/nativewebp"
)

func TestPrepareImagePreservesSupportedOriginals(t *testing.T) {
	fixtures := []struct {
		suffix string
		encode func(io.Writer, image.Image) error
	}{
		{".jpg", func(w io.Writer, i image.Image) error { return jpeg.Encode(w, i, nil) }},
		{".png", png.Encode},
		{".webp", func(w io.Writer, i image.Image) error { return nativewebp.Encode(w, i, nil) }},
		{".gif", func(w io.Writer, i image.Image) error { return gif.Encode(w, i, nil) }},
	}
	for _, tc := range fixtures {
		t.Run(tc.suffix, func(t *testing.T) {
			var b bytes.Buffer
			img := image.NewNRGBA(image.Rect(0, 0, 23, 17))
			img.SetNRGBA(3, 4, color.NRGBA{R: 73, G: 99, B: 173, A: 255})
			if err := tc.encode(&b, img); err != nil {
				t.Fatal(err)
			}
			original := b.Bytes()
			got, err := prepareImage(t.Context(), bytes.NewReader(original))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.body, original) || got.stored != got.original || got.stored.Suffix != tc.suffix || got.stored.Width != 23 || got.stored.Height != 17 {
				t.Fatalf("original bytes or metadata changed: %+v vs %+v", got.stored, got.original)
			}
		})
	}
}

func TestPrepareImageRejectsAnimationAndDamageSeparately(t *testing.T) {
	frame := image.NewPaletted(image.Rect(0, 0, 3, 4), color.Palette{color.Black, color.White})
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{1, 1}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"animated GIF", b.Bytes(), ErrUnsupportedFormat},
		{"truncated GIF", b.Bytes()[:b.Len()-2], ErrInvalidImage},
		{"SVG", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"/>`), ErrUnsupportedFormat},
		{"not an image", []byte("fake image"), ErrInvalidImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareImage(t.Context(), bytes.NewReader(tc.data))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v; want %v", err, tc.want)
			}
		})
	}
}

func TestPrepareImageFitsOversizeDimensions(t *testing.T) {
	var b bytes.Buffer
	original := image.NewNRGBA(image.Rect(0, 0, 10_240, 20))
	for x := range original.Bounds().Dx() {
		for y := range original.Bounds().Dy() {
			original.SetNRGBA(x, y, color.NRGBA{40, 80, 160, 255})
		}
	}
	if err := png.Encode(&b, original); err != nil {
		t.Fatal(err)
	}
	got, err := prepareImage(t.Context(), bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if got.original.Suffix != ".png" || got.original.Width != 10_240 || got.stored.Suffix != ".webp" || got.stored.Width != 8192 || got.stored.Height != 16 {
		t.Fatalf("unexpected dimensions: %+v vs %+v", got.stored, got.original)
	}
	decoded, format, err := image.Decode(bytes.NewReader(got.body))
	if err != nil || format != "webp" || decoded.Bounds().Dx() != 8192 || color.NRGBAModel.Convert(decoded.At(40, 3)) != (color.NRGBA{40, 80, 160, 255}) || !bytes.Contains(got.body[:min(len(got.body), 30)], []byte("VP8L")) {
		t.Fatalf("not a readable lossless WebP: %v", err)
	}
}

func TestFitLosslessWebPLimitsRetriesAndPreservesFirstSize(t *testing.T) {
	oversize := bytes.Repeat([]byte{1}, MaxStoredBytes+1)
	for _, fail := range []bool{false, true} {
		var sizes []int
		_, _, err := fitLosslessWebP(t.Context(), image.NewRGBA(image.Rect(0, 0, 128, 64)), 1, func(w io.Writer, img image.Image) error {
			sizes = append(sizes, img.Bounds().Dx())
			if len(sizes) <= maxWebPRetries || fail {
				_, err := w.Write(oversize)
				return err
			}
			return nativewebp.Encode(w, img, nil)
		})
		if fail && !errors.Is(err, ErrImageLimit) || !fail && err != nil {
			t.Fatalf("fail=%v: %v", fail, err)
		}
		if len(sizes) != 4 || sizes[0] != 128 || sizes[1] >= sizes[0] || sizes[2] >= sizes[1] || sizes[3] >= sizes[2] {
			t.Fatalf("unexpected attempt sizes: %v", sizes)
		}
	}
}

func TestPrepareImageCompressesBytesBeforeReducingDimensions(t *testing.T) {
	var b bytes.Buffer
	const w, h = 1300, 1320
	original := image.NewNRGBA(image.Rect(0, 0, w, h))
	original.SetNRGBA(4, 4, color.NRGBA{40, 80, 160, 255})
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&b, original); err != nil {
		t.Fatal(err)
	}
	if b.Len() <= MaxStoredBytes {
		t.Fatal("fixture is not over the stored byte limit")
	}
	got, err := prepareImage(t.Context(), bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if got.stored.Suffix != ".webp" || got.stored.Size > MaxStoredBytes || got.stored.Width != w || got.stored.Height != h {
		t.Fatalf("expected smaller bytes without resizing: %+v", got.stored)
	}
	decoded, _, err := image.Decode(bytes.NewReader(got.body))
	if err != nil || color.NRGBAModel.Convert(decoded.At(4, 4)) != (color.NRGBA{40, 80, 160, 255}) {
		t.Fatalf("pixel did not survive conversion: %v", err)
	}
}
