package vision

import (
	"encoding/json"
	"errors"
	"strings"
)

var errImageEcho = errors.New("model response included image input data")

// RejectEcho stops a verbatim echo of the image data, including a bare base64
// payload. It does not attempt to detect transformed pixels or descriptions.
func RejectEcho(url string, values ...string) error {
	_, data, ok := strings.Cut(url, ",")
	if !ok || data == "" {
		return nil
	}
	for _, value := range values {
		if strings.Contains(value, data) {
			return errImageEcho
		}
	}
	return nil
}

// RejectJSONEcho checks literal and JSON-escaped strings in structured output
// before it can be stored, passed to a tool, or replayed to the provider.
// Protocol validation remains the responsibility of the caller.
func RejectJSONEcho(url, raw string) error {
	if url == "" || raw == "" {
		return nil
	}
	if err := RejectEcho(url, raw); err != nil {
		return err
	}
	if !strings.Contains(raw, "\\") {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	for {
		v, err := d.Token()
		if err != nil {
			return nil
		}
		if text, ok := v.(string); ok {
			if err := RejectEcho(url, text); err != nil {
				return err
			}
		}
	}
}

// RejectModelImageEcho applies the verbatim echo guard to every supplied image.
func RejectModelImageEcho(images map[int][]ModelImage, structured bool, values ...string) error {
	for _, urls := range images {
		for _, url := range urls {
			if structured {
				for _, value := range values {
					if err := RejectJSONEcho(url.DataURL(), value); err != nil {
						return err
					}
				}
			} else if err := RejectEcho(url.DataURL(), values...); err != nil {
				return err
			}
		}
	}
	return nil
}
