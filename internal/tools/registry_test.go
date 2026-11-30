package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

func TestRegistryReportsFileAndSkillActivity(t *testing.T) {
	workspace := t.TempDir()
	// The actual filename contains a line separator that changes in the report.
	path := filepath.Join("project", "nested", "fi\u2028xture.txt")
	filename := filepath.Join(workspace, path)
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		t.Fatal(err)
	}
	putPrimitiveFile(t, filepath.Join(workspace, "skills", "sample-skill", "SKILL.md"),
		"---\nname: sample-skill\ndescription: internal fixture\n---\nprivate skill instructions\n", 0600)

	type activity struct{ name, detail string }
	var got []activity
	ctx := WithActivitySink(t.Context(), func(name, detail string) {
		if name == "write_file" {
			if _, err := os.Stat(filename); !os.IsNotExist(err) {
				t.Fatalf("write report did not precede dispatch: stat error %v", err)
			}
		}
		got = append(got, activity{name, detail})
	})
	r := New(workspace)
	calls := []struct {
		name string
		args any
		want string
	}{
		{"write_file", WriteArgs{Path: filepath.ToSlash(path), Content: primitivePtr("private file text"), Create: true}, `"created":true`},
		{"read_file", ReadArgs{Path: filename}, `"content":"private file text"`},
		{"list_skills", struct{}{}, `"name":"sample-skill"`},
		{"load_skill", LoadSkillArgs{Name: "sample-skill"}, "private skill instructions"},
	}
	for _, call := range calls {
		args, err := json.Marshal(call.args)
		if err != nil {
			t.Fatal(err)
		}
		if result := r.Execute(ctx, call.name, string(args)); !strings.Contains(result, call.want) {
			t.Fatalf("%s result = %s, want %q", call.name, result, call.want)
		}
	}
	if data, err := os.ReadFile(filename); err != nil || string(data) != "private file text" {
		t.Fatalf("file contents = %q, error %v", data, err)
	}
	want := []activity{
		{"write_file", "project/nested/fi�xture.txt"},
		{"read_file", activityPath(filename)},
		{"list_skills", ""},
		{"load_skill", "sample-skill"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("activity = %#v, want %#v", got, want)
	}
}

func TestRegistryDoesNotReportUndispatchedCalls(t *testing.T) {
	r := New(t.TempDir())
	ctx := WithActivitySink(t.Context(), func(name, detail string) {
		t.Errorf("unexpected activity %q %q", name, detail)
	})
	for _, call := range []struct{ name, args string }{
		{"unknown", `{}`},
		{"read_file", `["fixture.txt"]`},
		{"read_file", `{"path":true}`},
		{"read_file", `{"path":"fixture.txt"} {}`},
		{"read_file", `{}`},
		{"list_skills", `{"unexpected":"sensitive argument"}`},
		{"write_file", `{"path":"fixture.txt","create":true}`},
		{"load_skill", `{"name":"../not-a-skill"}`},
	} {
		if result := r.Execute(ctx, call.name, call.args); !strings.Contains(result, `"error":`) {
			t.Errorf("%s %s was not rejected: %s", call.name, call.args, result)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if result := r.Execute(canceled, "list_skills", "{}"); !strings.Contains(result, "tool call canceled") {
		t.Fatalf("canceled tool result = %s", result)
	}
	if result := r.Execute(WithActivitySink(ctx, nil), "list_skills", "{}"); !strings.Contains(result, `"skills":[]`) {
		t.Fatalf("nil sink tool result = %s", result)
	}
}

func TestActivityPathIsBoundedAndOneLine(t *testing.T) {
	atLimit := "dir/" + strings.Repeat("猫", 92) + ".txt"
	head := strings.Repeat("猫", 43)
	tail := strings.Repeat("🐾", 40)
	longStart := "/root/\n" + head
	longEnd := tail + "\x1b\u0085\u2028\u2029\u202e\u2066.txt"
	shortened := "/root/�" + head + "…" + tail + "������.txt"

	for _, tc := range []struct{ name, path, want string }{
		{"relative path", "./project//nested/../fixture.txt", "./project//nested/../fixture.txt"},
		{"absolute path", "/var/tmp/fixture.txt", "/var/tmp/fixture.txt"},
		{"100 code points", atLimit, atLimit},
		{"101 code points", longStart + "/" + longEnd, shortened},
		{"long path", longStart + "/discarded/目录/" + longEnd, shortened},
		{"malformed UTF-8", "nested/fi\xff\xfexture.txt", "nested/fi��xture.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := activityPath(tc.path); got != tc.want {
				t.Errorf("activityPath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestShellSchemaRequiresDescription(t *testing.T) {
	var schema struct {
		Required   []string
		Properties map[string]struct {
			Type                 string
			MinLength, MaxLength int
		}
	}
	for _, def := range New(t.TempDir()).Definitions() {
		if def.Name == "run_shell" {
			if err := json.Unmarshal(def.Parameters, &schema); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if !slices.Contains(schema.Required, "command") || !slices.Contains(schema.Required, "description") {
		t.Fatalf("wrong required properties: %v", schema.Required)
	}
	description := schema.Properties["description"]
	if description.Type != "string" || description.MinLength != 1 || description.MaxLength != 80 {
		t.Fatalf("wrong description schema: %+v", description)
	}
}
