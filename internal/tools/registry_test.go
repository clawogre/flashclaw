package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryVersionWireContract(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "fixture.txt")
	if err := os.WriteFile(filename, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	r := New(dir)
	var read map[string]any
	if err := json.Unmarshal([]byte(r.Execute(t.Context(), "read_file", "{\"path\":\"fixture.txt\",\"max_chars\":1}")), &read); err != nil {
		t.Fatal(err)
	}
	if read["version"] != "ba7816bf" || read["sha256"] != nil || read["content"] != "a" || read["next_char"] != float64(2) {
		t.Fatalf("wrong model-facing paging or version fields: %v", read)
	}
	for _, args := range []string{
		"{\"path\":\"fixture.txt\",\"start_char\":1,\"content\":\"x\",\"expected_sha256\":\"ba7816bf\"}",
		"{\"path\":\"fixture.txt\",\"start_char\":1,\"content\":\"x\",\"expected_version\":\"ba7816bf1234\"}",
		"{\"path\":\"fixture.txt\",\"start_char\":1,\"content\":\"x\",\"expected_version\":\"ffffffff\"}",
	} {
		if result := r.Execute(t.Context(), "write_file", args); !strings.Contains(result, "\"error\"") {
			t.Fatalf("expected write rejection: %s", result)
		}
	}
	var written map[string]any
	if err := json.Unmarshal([]byte(r.Execute(t.Context(), "write_file", "{\"path\":\"fixture.txt\",\"start_char\":1,\"content\":\"x\",\"expected_version\":\"ba7816bf\"}")), &written); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filename)
	version, _ := written["version"].(string)
	if err != nil || string(data) != "xabc" || len(version) != 8 || version == "ba7816bf" || written["sha256"] != nil {
		t.Fatalf("wrong write result (%v, error %v, new version present %t)", written, err, len(version) == 8)
	}
}
