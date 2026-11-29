package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func primitivePtr[T any](v T) *T { return &v }

func putPrimitiveFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readPrimitive(t *testing.T, workspace string, args ReadArgs) textResult {
	t.Helper()
	v, err := readFile(workspace, args)
	if err != nil {
		t.Fatal(err)
	}
	return v.(textResult)
}

func writePrimitive(t *testing.T, workspace string, args WriteArgs) writeResult {
	t.Helper()
	v, err := writeFile(workspace, args)
	if err != nil {
		t.Fatal(err)
	}
	return v.(writeResult)
}

func primitiveError(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), contains) {
		t.Fatalf("error = %v; want %q", err, contains)
	}
}

func TestWorkspaceReadAccessAndUnicode(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	outside := filepath.Join(dir, "outside.txt")
	putPrimitiveFile(t, outside, "abc", 0600)
	putPrimitiveFile(t, filepath.Join(ws, "inside.txt"), "é\r\n猫😀\nend", 0600)
	for _, path := range []string{outside, "../outside.txt"} {
		out := readPrimitive(t, ws, ReadArgs{Path: path})
		if out.Content != "abc" || out.Version != "ba7816bf" || out.Truncated {
			t.Fatalf("read %q = %+v", path, out)
		}
		b, err := json.Marshal(out)
		if err != nil || string(b) != `{"content":"abc","truncated":false,"version":"ba7816bf"}` {
			t.Fatalf("JSON = %s (%v)", b, err)
		}
	}
	path := "inside.txt"
	first := readPrimitive(t, ws, ReadArgs{Path: path, MaxChars: primitivePtr(3)})
	if first.Content != "é\r\n" || !first.Truncated || first.NextChar != 4 {
		t.Fatalf("first = %+v", first)
	}
	next := readPrimitive(t, ws, ReadArgs{Path: path, StartChar: &first.NextChar})
	if next.Content != "猫😀\nend" || next.Truncated || next.Version != first.Version {
		t.Fatalf("next = %+v", next)
	}
	line := readPrimitive(t, ws, ReadArgs{Path: path, StartLine: primitivePtr(2), MaxChars: primitivePtr(1)})
	if line.Content != "猫" || line.NextChar != 5 || line.Version != first.Version {
		t.Fatalf("line = %+v", line)
	}
	anchor := readPrimitive(t, ws, ReadArgs{Path: path, StartText: primitivePtr("😀\n")})
	if anchor.Content != "😀\nend" || anchor.Version != first.Version {
		t.Fatalf("anchor = %+v", anchor)
	}
	putPrimitiveFile(t, filepath.Join(dir, "foreign", "nested", "keep"), "nested", 0600)
	putPrimitiveFile(t, filepath.Join(dir, "foreign", "marker"), "outside through symlink", 0600)
	if err := os.Symlink(filepath.Join(dir, "foreign", "nested"), filepath.Join(ws, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	linked := readPrimitive(t, ws, ReadArgs{Path: "alias/../marker"})
	if linked.Content != "outside through symlink" {
		t.Fatalf("read through symlink = %+v", linked)
	}
}

func TestWorkspaceReadLimitsAndInvalidSelectors(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct{ name, raw, message string }{
		{"nul", "n\x00l", "control"},
		{"control", "x\u0085y", "control"},
		{"invalid-utf8", "a\xffb", "UTF-8"},
		{"oversized", strings.Repeat("a", maxFileBytes+1), "byte limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putPrimitiveFile(t, filepath.Join(ws, tc.name), tc.raw, 0600)
			_, err := readFile(ws, ReadArgs{Path: tc.name})
			primitiveError(t, err, tc.message)
		})
	}
	_, err := readFile(ws, ReadArgs{Path: "."})
	primitiveError(t, err, "regular file")
	putPrimitiveFile(t, filepath.Join(ws, "at-cap"), strings.Repeat("a", maxFileBytes), 0600)
	defaultLimit := readPrimitive(t, ws, ReadArgs{Path: "at-cap"})
	if len(defaultLimit.Content) != 5000 || defaultLimit.NextChar != 5001 || !defaultLimit.Truncated {
		t.Fatalf("default excerpt: len=%d, next=%d", len(defaultLimit.Content), defaultLimit.NextChar)
	}
	maxLimit := readPrimitive(t, ws, ReadArgs{Path: "at-cap", MaxChars: primitivePtr(20000)})
	if len(maxLimit.Content) != 20000 || maxLimit.NextChar != 20001 || !maxLimit.Truncated {
		t.Fatalf("max excerpt: len=%d, next=%d", len(maxLimit.Content), maxLimit.NextChar)
	}
	putPrimitiveFile(t, filepath.Join(ws, "anchors"), "banana\n猫", 0600)
	for _, tc := range []struct {
		args    ReadArgs
		message string
	}{
		{ReadArgs{StartLine: primitivePtr(2), StartText: primitivePtr("猫")}, "at most one"},
		{ReadArgs{StartText: primitivePtr("ana")}, "not unique"},
		{ReadArgs{StartText: primitivePtr("ANA")}, "not found"},
		{ReadArgs{StartText: primitivePtr("")}, "empty"},
		{ReadArgs{StartChar: primitivePtr(0)}, "positive"},
		{ReadArgs{StartChar: primitivePtr(9)}, "outside"},
		{ReadArgs{StartLine: primitivePtr(3)}, "outside"},
		{ReadArgs{MaxChars: primitivePtr(20001)}, "max_chars"},
	} {
		tc.args.Path = "anchors"
		_, err := readFile(ws, tc.args)
		primitiveError(t, err, tc.message)
	}
}

func TestWorkspaceWriteCreateInsertOverwrite(t *testing.T) {
	ws := t.TempDir()
	path := "note"
	out := writePrimitive(t, ws, WriteArgs{Path: path, Create: true, Content: primitivePtr("abc")})
	if !out.Created || out.Version != "ba7816bf" {
		t.Fatalf("create = %+v", out)
	}
	absolute := filepath.Join(ws, path)
	info, err := os.Stat(absolute)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("new mode = %v", info.Mode())
	}
	if err := os.Chmod(absolute, 0640); err != nil {
		t.Fatal(err)
	}
	insert := writePrimitive(t, ws, WriteArgs{Path: path, Content: primitivePtr("猫\r\n"), StartText: primitivePtr("b"), ExpectedVersion: &out.Version})
	if insert.Created || readPrimitive(t, ws, ReadArgs{Path: path}).Content != "a猫\r\nbc" {
		t.Fatalf("insert = %+v", insert)
	}
	line := writePrimitive(t, ws, WriteArgs{Path: path, Content: primitivePtr("2"), StartLine: primitivePtr(2), ExpectedVersion: &insert.Version})
	lineText := readPrimitive(t, ws, ReadArgs{Path: path})
	if lineText.Content != "a猫\r\n2bc" || lineText.Version != line.Version {
		t.Fatalf("line insert = %+v", lineText)
	}
	last := utf8.RuneCountInString(lineText.Content) + 1
	appended := writePrimitive(t, ws, WriteArgs{Path: path, Content: primitivePtr("!"), StartChar: &last, ExpectedVersion: &line.Version})
	if readPrimitive(t, ws, ReadArgs{Path: path}).Content != "a猫\r\n2bc!" {
		t.Fatal("append did not preserve original bytes")
	}
	_, err = writeFile(ws, WriteArgs{Path: path, Content: primitivePtr("stale"), Overwrite: true, ExpectedVersion: &out.Version})
	primitiveError(t, err, "write conflict")
	replaced := writePrimitive(t, ws, WriteArgs{Path: path, Content: primitivePtr(""), Overwrite: true, ExpectedVersion: &appended.Version})
	if final := readPrimitive(t, ws, ReadArgs{Path: path}); final.Content != "" || final.Version != "e3b0c442" || final.Version != replaced.Version {
		t.Fatalf("overwrite = %+v", final)
	}
	info, err = os.Stat(absolute)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0640 {
		t.Fatalf("replacement mode = %v", info.Mode())
	}
	entries, err := os.ReadDir(ws)
	if err != nil || len(entries) != 1 {
		t.Fatalf("write temp files leaked: %v, %v", entries, err)
	}
}

func TestWorkspaceWriteRejectsUnsafeOperations(t *testing.T) {
	ws := t.TempDir()
	putPrimitiveFile(t, filepath.Join(ws, "old"), "abc", 0600)
	putPrimitiveFile(t, filepath.Join(ws, "flashclaw.yaml"), "test fixture only", 0600)
	putPrimitiveFile(t, filepath.Join(ws, "prompts", "base"), "test fixture only", 0600)
	content := primitivePtr("new")
	version := primitivePtr("ba7816bf")
	for _, tc := range []struct {
		args    WriteArgs
		message string
	}{
		{WriteArgs{Path: "old", Content: content, Create: true}, "missing file"},
		{WriteArgs{Path: "old", Content: content, ExpectedVersion: version}, "choose"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true}, "expected_version"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true, ExpectedVersion: primitivePtr("BA7816BF")}, "lowercase"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true, ExpectedVersion: primitivePtr(strings.Repeat("a", 64))}, "eight"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true, ExpectedVersion: version, StartLine: primitivePtr(1)}, "starting position"},
		{WriteArgs{Path: "old", Content: content, ExpectedVersion: version, StartChar: primitivePtr(5)}, "outside"},
		{WriteArgs{Path: "old", Content: content, ExpectedVersion: version, StartText: primitivePtr("different")}, "not found"},
		{WriteArgs{Path: "new", Content: content, Create: true, ExpectedVersion: version}, "create cannot"},
		{WriteArgs{Path: "new", Create: true}, "content is required"},
		{WriteArgs{Path: "new", Content: primitivePtr("bad\x00"), Create: true}, "invalid content"},
		{WriteArgs{Path: "../escape", Content: content, Create: true}, "safe workspace-relative"},
		{WriteArgs{Path: filepath.Join(ws, "absolute"), Content: content, Create: true}, "safe workspace-relative"},
		{WriteArgs{Path: "flashclaw.yaml", Content: content, Create: true}, "reserved"},
		{WriteArgs{Path: "prompts/anything", Content: content, Create: true}, "reserved"},
		{WriteArgs{Path: "skills/anything", Content: content, Create: true}, "reserved"},
	} {
		_, err := writeFile(ws, tc.args)
		primitiveError(t, err, tc.message)
	}
	putPrimitiveFile(t, filepath.Join(ws, "max-size"), strings.Repeat("a", maxFileBytes), 0600)
	capVersion := readPrimitive(t, ws, ReadArgs{Path: "max-size"}).Version
	_, err := writeFile(ws, WriteArgs{Path: "max-size", Content: content, StartChar: primitivePtr(1), ExpectedVersion: &capVersion})
	primitiveError(t, err, "result would exceed")
	if err := os.Symlink("prompts", filepath.Join(ws, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err = writeFile(ws, WriteArgs{Path: "alias/escape", Content: content, Create: true})
	primitiveError(t, err, "real directories")
	if err := os.Symlink("old", filepath.Join(ws, "file-alias")); err != nil {
		t.Fatal(err)
	}
	_, err = writeFile(ws, WriteArgs{Path: "file-alias", Content: content, Overwrite: true, ExpectedVersion: version})
	primitiveError(t, err, "regular file")
	putPrimitiveFile(t, filepath.Join(ws, "nested", "actual-skills", "keep"), "test fixture only", 0600)
	if err := os.Symlink("nested/actual-skills", filepath.Join(ws, "skills")); err != nil {
		t.Fatal(err)
	}
	_, err = writeFile(ws, WriteArgs{Path: "nested/actual-skills/escape", Content: content, Create: true})
	primitiveError(t, err, "reserved workspace location")
	if current := readPrimitive(t, ws, ReadArgs{Path: "old"}).Content; current != "abc" {
		t.Fatalf("unexpected write: %q", current)
	}
}

func TestWorkspaceSkillListAndLoad(t *testing.T) {
	ws := t.TempDir()
	skill := func(name, content string) {
		putPrimitiveFile(t, filepath.Join(ws, "skills", name, "SKILL.md"), content, 0600)
	}
	zeta := "---\r\nname: zeta\r\ndescription: >-\r\n  First line\r\n  second line\r\nextra: ignored\r\n---\r\nPrivate instructions body 😀\r\n"
	skill("zeta", zeta)
	skill("alpha", "---\nname: alpha\ndescription: "+strings.Repeat("猫", 101)+"\n---\nRead text, do not execute scripts.")
	skill("bad-yaml", "---\nname: bad-yaml\ndescription: [\n---\n")
	skill("missing-key", "---\nname: missing-key\n---\n")
	skill("wrong-name", "---\nname: other\ndescription: test\n---\n")
	skill("bad-type", "---\nname: bad-type\ndescription: [not, text]\n---\n")
	skill("duplicate", "---\nname: duplicate\ndescription: one\ndescription: two\n---\n")
	skill("huge-header", "---\nname: huge-header\ndescription: "+strings.Repeat("x", maxSkillFrontmatter)+"\n---\n")
	skill("large-file", "---\nname: large-file\ndescription: should be skipped\n---\n"+strings.Repeat("x", maxFileBytes))
	got, err := listSkills(ws)
	if err != nil {
		t.Fatal(err)
	}
	list := got.(skillList)
	if list.Truncated || len(list.Skills) != 2 {
		t.Fatalf("list = %+v", list)
	}
	if list.Skills[0].Name != "alpha" || list.Skills[0].Description != strings.Repeat("猫", 100) || list.Skills[1] != (skillSummary{"zeta", "First line second line"}) {
		t.Fatalf("list = %+v", list)
	}
	value, err := loadSkill(ws, LoadSkillArgs{Name: "zeta"})
	if err != nil {
		t.Fatal(err)
	}
	full := value.(textResult)
	if full.Content != zeta || full.Truncated {
		t.Fatalf("load = %+v", full)
	}
	value, err = loadSkill(ws, LoadSkillArgs{Name: "zeta", MaxChars: primitivePtr(3)})
	if err != nil {
		t.Fatal(err)
	}
	partial := value.(textResult)
	if partial.Content != "---" || !partial.Truncated || partial.NextChar != 4 || partial.Version != full.Version {
		t.Fatalf("partial load = %+v", partial)
	}
	_, err = loadSkill(ws, LoadSkillArgs{Name: "../alpha"})
	primitiveError(t, err, "safe skill directory name")
	_, err = loadSkill(ws, LoadSkillArgs{Name: "large-file"})
	primitiveError(t, err, "byte limit")
	if err := os.Symlink("zeta", filepath.Join(ws, "skills", "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err = loadSkill(ws, LoadSkillArgs{Name: "alias"})
	primitiveError(t, err, "real directories")
}

func TestWorkspaceSkillScanEntryCap(t *testing.T) {
	ws := t.TempDir()
	got, err := listSkills(ws)
	if err != nil || len(got.(skillList).Skills) != 0 {
		t.Fatalf("empty skills = %+v, %v", got, err)
	}
	for i := range maxSkillEntries + 1 {
		name := fmt.Sprintf("item-%03d", i)
		putPrimitiveFile(t, filepath.Join(ws, "skills", name, "SKILL.md"), "---\nname: "+name+"\ndescription: test\n---\n", 0600)
	}
	got, err = listSkills(ws)
	if err != nil {
		t.Fatal(err)
	}
	list := got.(skillList)
	if !list.Truncated || len(list.Skills) != maxSkillEntries {
		t.Fatalf("scan cap = %t, %d", list.Truncated, len(list.Skills))
	}
	for i := 1; i < len(list.Skills); i++ {
		if list.Skills[i-1].Name >= list.Skills[i].Name {
			t.Fatal("skill list is not sorted")
		}
	}
}
