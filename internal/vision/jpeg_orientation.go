package vision

import (
	"encoding/binary"
	"image"
	"image/color"
)

// jpegOrientation reads the orientation tag in an EXIF APP1 segment before
// the first scan. Missing or unusable metadata leaves the pixels unchanged.
func jpegOrientation(body []byte) int {
	if len(body) < 2 || body[0] != 0xff || body[1] != 0xd8 {
		return 1
	}
	for p := body[2:]; len(p) > 0 && p[0] == 0xff; {
		for len(p) > 0 && p[0] == 0xff {
			p = p[1:]
		}
		if len(p) < 3 || p[0] == 0xda || p[0] == 0xd9 {
			break
		}
		marker := p[0]
		p = p[1:]
		n := int(binary.BigEndian.Uint16(p))
		if n < 2 || n > len(p) {
			break
		}
		if marker == 0xe1 && n >= 8 && string(p[2:8]) == "Exif\x00\x00" {
			if orientation := tiffOrientation(p[8:n]); orientation != 0 {
				return orientation
			}
		}
		p = p[n:]
	}
	return 1
}

func tiffOrientation(p []byte) int {
	if len(p) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch string(p[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0
	}
	offset := int64(order.Uint32(p[4:8]))
	if order.Uint16(p[2:4]) != 42 || offset < 8 || offset > int64(len(p)-2) {
		return 0
	}
	dir := p[offset:]
	count := int(order.Uint16(dir))
	entries := dir[2:]
	if count > len(entries)/12 {
		return 0
	}
	for i := range count {
		entry := entries[i*12 : (i+1)*12]
		if order.Uint16(entry) != 0x0112 || order.Uint16(entry[2:]) != 3 || order.Uint32(entry[4:]) != 1 {
			continue
		}
		if value := int(order.Uint16(entry[8:])); value >= 1 && value <= 8 {
			return value
		}
	}
	return 0
}

// orientedJPEG exposes display coordinates without allocating an extra raster.
type orientedJPEG struct {
	image.Image
	orientation int
}

func (img orientedJPEG) Bounds() image.Rectangle {
	b := img.Image.Bounds()
	if img.orientation >= 5 {
		return image.Rect(0, 0, b.Dy(), b.Dx())
	}
	return image.Rect(0, 0, b.Dx(), b.Dy())
}

func (img orientedJPEG) At(x, y int) color.Color {
	b := img.Image.Bounds()
	w, h := b.Dx()-1, b.Dy()-1
	switch img.orientation {
	case 2:
		x = w - x
	case 3:
		x, y = w-x, h-y
	case 4:
		y = h - y
	case 5:
		x, y = y, x
	case 6:
		x, y = y, h-x
	case 7:
		x, y = w-y, h-x
	case 8:
		x, y = w-y, x
	}
	return img.Image.At(x+b.Min.X, y+b.Min.Y)
}
