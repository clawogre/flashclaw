package vision

import (
	"encoding/json"
	"fmt"
	"testing"
)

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
