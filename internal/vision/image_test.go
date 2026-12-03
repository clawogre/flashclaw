package vision

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReadNormalizesJPEGAndPNG(t *testing.T) {
	for _, tc := range []struct {
		name         string
		typeAndMagic string
		encode       func(io.Writer, image.Image) error
	}{{"JPEG", "image/jpeg", func(w io.Writer, i image.Image) error { return jpeg.Encode(w, i, nil) }}, {"PNG", "image/png", png.Encode}} {
		t.Run(tc.name, func(t *testing.T) {
			orig := image.NewRGBA(image.Rect(0, 0, 12, 8))
			for y := range 8 {
				for x := range 12 {
					orig.SetRGBA(x, y, color.RGBA{R: 211, G: 34, B: 63, A: 255})
				}
			}
			var b bytes.Buffer
			if err := tc.encode(&b, orig); err != nil {
				t.Fatal(err)
			}
			// Add synthetic non-pixel content as well as trailing bytes.
			const marker = "not visual fixture content"
			data := b.Bytes()
			if tc.name == "JPEG" {
				comment := append([]byte{0xff, 0xfe, 0, byte(2 + len(marker))}, marker...)
				data = bytes.Join([][]byte{data[:2], comment, data[2:]}, nil)
			} else {
				text := append([]byte("tEXtComment\x00"), marker...)
				chunk := binary.BigEndian.AppendUint32(nil, uint32(len(text)-4))
				chunk = binary.BigEndian.AppendUint32(append(chunk, text...), crc32.ChecksumIEEE(text))
				data = bytes.Join([][]byte{data[:33], chunk, data[33:]}, nil)
			}
			got, err := Read(bytes.NewReader(append(data, marker...)))
			if err != nil {
				t.Fatal(err)
			}
			encoded, ok := strings.CutPrefix(got.DataURL(), "data:"+tc.typeAndMagic+";base64,")
			if !ok {
				t.Fatal("unexpected data URL prefix")
			}
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil || bytes.Contains(decoded, []byte(marker)) {
				t.Fatalf("recoded image retained fixture metadata or was invalid: %v", err)
			}
			img, _, err := image.Decode(bytes.NewReader(decoded))
			if err != nil || img.Bounds() != orig.Bounds() {
				t.Fatalf("invalid recoded dimensions: %v", err)
			}
			r, g, blue, _ := img.At(4, 4).RGBA()
			if r <= 0xa000 || g >= 0x5000 || blue >= 0x6000 {
				t.Fatal("recoded pixel no longer matches synthetic fixture")
			}
			serialized, err := json.Marshal(got) //nolint:staticcheck // Assert that ordinary JSON cannot expose the image bytes.
			if err != nil || string(serialized) != "{}" {
				t.Fatal("image bytes became serializable as ordinary JSON")
			}
		})
	}
}

func TestImageFormattingOmitsBytes(t *testing.T) {
	img := Image{mediaType: "image/jpeg", data: []byte("private fixture image bytes")}
	part := img.ForModel()
	for _, v := range []any{img, &img, part, &part} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
			if got := fmt.Sprintf(format, v); got != "[vision image omitted]" {
				t.Fatalf("format %s did not omit image", format)
			}
		}
		if encoded, err := json.Marshal(v); err != nil || string(encoded) != "{}" {
			t.Fatal("ordinary JSON serialization exposed image data")
		}
	}
}

func TestReadPNGRemovesUnusedAndInvisibleColors(t *testing.T) {
	bounds := image.Rect(0, 0, 2, 1)
	visible := color.NRGBA{R: 211, G: 34, B: 63, A: 255}
	hidden := color.NRGBA{R: 19, G: 23, B: 31}
	paletted := image.NewPaletted(bounds, color.Palette{visible, hidden, color.NRGBA{R: 17, G: 29, B: 47, A: 255}})
	paletted.SetColorIndex(1, 0, 1)
	raster := image.NewNRGBA(bounds)
	raster.SetNRGBA(0, 0, visible)
	raster.SetNRGBA(1, 0, hidden)
	raster16 := image.NewNRGBA64(bounds)
	raster16.Set(0, 0, visible)
	raster16.SetNRGBA64(1, 0, color.NRGBA64{R: 0xe123, G: 0xe456, B: 0xe789})
	for _, tc := range []struct {
		name string
		img  image.Image
	}{{"indexed", paletted}, {"direct 8-bit", raster}, {"direct 16-bit", raster16}} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			if err := png.Encode(&b, tc.img); err != nil {
				t.Fatal(err)
			}
			got, err := Read(&b)
			if err != nil {
				t.Fatal(err)
			}
			out, err := png.Decode(bytes.NewReader(got.data))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := out.(*image.Paletted); ok {
				t.Fatal("normalized output retained a palette")
			}
			if out.At(1, 0) != (color.NRGBA{}) && out.At(1, 0) != (color.NRGBA64{}) {
				t.Fatal("normalized output retained invisible colors")
			}
			if c := color.NRGBAModel.Convert(out.At(0, 0)); c != visible {
				t.Fatal("normalized output changed the visible pixel")
			}
		})
	}
}

func TestReadRejectsImagesBeforeUnboundedWork(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	patchDimensions := func(width, height uint32) []byte {
		data := bytes.Clone(b.Bytes())
		binary.BigEndian.PutUint32(data[16:20], width)
		binary.BigEndian.PutUint32(data[20:24], height)
		binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
		return data
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	jpegBytes := jpg.Bytes()
	sof := bytes.Index(jpegBytes, []byte{0xff, 0xc0})
	if sof < 2 || sof+9 > len(jpegBytes) {
		t.Fatal("fixture missing baseline JPEG frame header")
	}
	binary.BigEndian.PutUint16(jpegBytes[sof+7:sof+9], maxSide+1)
	for _, tc := range []struct {
		name string
		r    io.Reader
		want error
	}{
		{"unsupported format", strings.NewReader("GIF89a"), ErrInvalidImage},
		{"unreadable", iotest.ErrReader(errors.New("private fixture I/O error")), ErrInvalidImage},
		{"not just header", bytes.NewReader(b.Bytes()[:33]), ErrInvalidImage},
		{"source budget", strings.NewReader(strings.Repeat("a", MaxSourceBytes+1)), ErrImageLimit},
		{"PNG side budget", bytes.NewReader(patchDimensions(maxSide+1, 1)), ErrImageLimit},
		{"JPEG side budget", bytes.NewReader(jpegBytes), ErrImageLimit},
		{"pixel budget", bytes.NewReader(patchDimensions(maxSide, maxSide)), ErrImageLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Read(tc.r)
			if !errors.Is(err, tc.want) || got.DataURL() != "" {
				t.Fatalf("wanted no image and %v, got %v", tc.want, err)
			}
		})
	}
}

func TestReadRejectsOverBudgetNormalizedOutput(t *testing.T) {
	i := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	r := rand.New(rand.NewChaCha8([32]byte{1, 2, 3}))
	for n := range i.Pix {
		i.Pix[n] = byte(r.Uint32())
	}
	var b bytes.Buffer
	if err := png.Encode(&b, i); err != nil {
		t.Fatal(err)
	}
	if b.Len() >= MaxSourceBytes || b.Len() <= maxImageBytes {
		t.Fatal("fixture does not exercise the encoder cap independently")
	}
	got, err := Read(&b)
	if !errors.Is(err, ErrImageLimit) || got.DataURL() != "" {
		t.Fatalf("oversized recoded image was not rejected: %v", err)
	}
}
