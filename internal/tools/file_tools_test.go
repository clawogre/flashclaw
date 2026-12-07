package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func putPrimitiveFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
	require.NoError(t, os.Chmod(path, mode))
}

func readPrimitive(t *testing.T, workspace string, args ReadArgs) textResult {
	t.Helper()
	v, err := readFile(workspace, args)
	require.NoError(t, err)
	return v.(textResult)
}

func writePrimitive(t *testing.T, workspace string, args WriteArgs) writeResult {
	t.Helper()
	v, err := writeFile(workspace, "", args)
	require.NoError(t, err)
	return v.(writeResult)
}

func primitiveError(t *testing.T, err error, contains string) {
	t.Helper()
	require.ErrorContains(t, err, contains, "error = %v; want %q", err, contains)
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
	first := readPrimitive(t, ws, ReadArgs{Path: path, MaxChars: new(3)})
	if first.Content != "é\r\n" || !first.Truncated || first.NextChar != 4 {
		t.Fatalf("first = %+v", first)
	}
	next := readPrimitive(t, ws, ReadArgs{Path: path, StartChar: &first.NextChar})
	if next.Content != "猫😀\nend" || next.Truncated || next.Version != first.Version {
		t.Fatalf("next = %+v", next)
	}
	line := readPrimitive(t, ws, ReadArgs{Path: path, StartLine: new(2), MaxChars: new(1)})
	if line.Content != "猫" || line.NextChar != 5 || line.Version != first.Version {
		t.Fatalf("line = %+v", line)
	}
	anchor := readPrimitive(t, ws, ReadArgs{Path: path, StartText: new("😀\n")})
	if anchor.Content != "😀\nend" || anchor.Version != first.Version {
		t.Fatalf("anchor = %+v", anchor)
	}
	putPrimitiveFile(t, filepath.Join(dir, "foreign", "nested", "keep"), "nested", 0600)
	putPrimitiveFile(t, filepath.Join(dir, "foreign", "marker"), "outside through symlink", 0600)
	if err := os.Symlink(filepath.Join(dir, "foreign", "nested"), filepath.Join(ws, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	linked := readPrimitive(t, ws, ReadArgs{Path: "alias/../marker"})
	require.Equal(t, "outside through symlink", linked.Content, "read through symlink = %+v", linked)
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
	maxLimit := readPrimitive(t, ws, ReadArgs{Path: "at-cap", MaxChars: new(20000)})
	if len(maxLimit.Content) != 20000 || maxLimit.NextChar != 20001 || !maxLimit.Truncated {
		t.Fatalf("max excerpt: len=%d, next=%d", len(maxLimit.Content), maxLimit.NextChar)
	}
	putPrimitiveFile(t, filepath.Join(ws, "anchors"), "banana\n猫", 0600)
	for _, tc := range []struct {
		args    ReadArgs
		message string
	}{
		{ReadArgs{StartLine: new(2), StartText: new("猫")}, "at most one"},
		{ReadArgs{StartText: new("ana")}, "not unique"},
		{ReadArgs{StartText: new("ANA")}, "not found"},
		{ReadArgs{StartText: new("")}, "empty"},
		{ReadArgs{StartChar: new(0)}, "positive"},
		{ReadArgs{StartChar: new(9)}, "outside"},
		{ReadArgs{StartLine: new(3)}, "outside"},
		{ReadArgs{MaxChars: new(20001)}, "max_chars"},
	} {
		tc.args.Path = "anchors"
		_, err := readFile(ws, tc.args)
		primitiveError(t, err, tc.message)
	}
}

func TestWriteFile(t *testing.T) {
	t.Run("create insert overwrite", testWriteFileCreateInsertOverwrite)
	t.Run("invalid operations", testWriteFileRejectsInvalidOperations)
	t.Run("workspace and outside paths", testWriteFilePaths)
	t.Run("symbolic links", testWriteFileSymlinks)
	t.Run("system permissions", testWriteFilePermissions)
	t.Run("concurrent create", testWriteFileConcurrentCreate)
}

func testWriteFileCreateInsertOverwrite(t *testing.T) {
	ws := t.TempDir()
	path := "note"
	out := writePrimitive(t, ws, WriteArgs{Path: path, Create: true, Content: new("abc")})
	if !out.Created || out.Version != "ba7816bf" {
		t.Fatalf("create = %+v", out)
	}
	absolute := filepath.Join(ws, path)
	info, err := os.Stat(absolute)
	require.NoError(t, err)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("new mode = %v", info.Mode())
	}
	require.NoError(t, os.Chmod(absolute, 0640))
	insert := writePrimitive(t, ws, WriteArgs{Path: path, Content: new("猫\r\n"), StartText: new("b"), ExpectedVersion: &out.Version})
	if insert.Created || readPrimitive(t, ws, ReadArgs{Path: path}).Content != "a猫\r\nbc" {
		t.Fatalf("insert = %+v", insert)
	}
	line := writePrimitive(t, ws, WriteArgs{Path: path, Content: new("2"), StartLine: new(2), ExpectedVersion: &insert.Version})
	lineText := readPrimitive(t, ws, ReadArgs{Path: path})
	if lineText.Content != "a猫\r\n2bc" || lineText.Version != line.Version {
		t.Fatalf("line insert = %+v", lineText)
	}
	last := utf8.RuneCountInString(lineText.Content) + 1
	appended := writePrimitive(t, ws, WriteArgs{Path: path, Content: new("!"), StartChar: &last, ExpectedVersion: &line.Version})
	require.Equal(t, "a猫\r\n2bc!", readPrimitive(t, ws, ReadArgs{Path: path}).Content, "append did not preserve original bytes")
	_, err = writeFile(ws, "", WriteArgs{Path: path, Content: new("stale"), Overwrite: true, ExpectedVersion: &out.Version})
	primitiveError(t, err, "write conflict")
	replaced := writePrimitive(t, ws, WriteArgs{Path: path, Content: new(""), Overwrite: true, ExpectedVersion: &appended.Version})
	if final := readPrimitive(t, ws, ReadArgs{Path: path}); final.Content != "" || final.Version != "e3b0c442" || final.Version != replaced.Version {
		t.Fatalf("overwrite = %+v", final)
	}
	info, err = os.Stat(absolute)
	require.NoError(t, err)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0640 {
		t.Fatalf("replacement mode = %v", info.Mode())
	}
	entries, err := os.ReadDir(ws)
	if err != nil || len(entries) != 1 {
		t.Fatalf("write temp files leaked: %v, %v", entries, err)
	}
}

func testWriteFileRejectsInvalidOperations(t *testing.T) {
	ws := t.TempDir()
	putPrimitiveFile(t, filepath.Join(ws, "old"), "abc", 0600)
	content := new("new")
	version := new("ba7816bf")
	for _, tc := range []struct {
		args    WriteArgs
		message string
	}{
		{WriteArgs{Path: "old", Content: content, Create: true}, "missing file"},
		{WriteArgs{Path: "old", Content: content, ExpectedVersion: version}, "choose"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true}, "expected_version"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true, ExpectedVersion: new("BA7816BF")}, "lowercase"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true, ExpectedVersion: new(strings.Repeat("a", 64))}, "eight"},
		{WriteArgs{Path: "old", Content: content, Overwrite: true, ExpectedVersion: version, StartLine: new(1)}, "starting position"},
		{WriteArgs{Path: "old", Content: content, ExpectedVersion: version, StartChar: new(5)}, "outside"},
		{WriteArgs{Path: "old", Content: content, ExpectedVersion: version, StartText: new("different")}, "not found"},
		{WriteArgs{Path: "new", Content: content, Create: true, ExpectedVersion: version}, "create cannot"},
		{WriteArgs{Path: "new", Create: true}, "content is required"},
		{WriteArgs{Path: "new", Content: new("bad\x00"), Create: true}, "invalid content"},
		{WriteArgs{Content: content, Create: true}, "path is required"},
		{WriteArgs{Path: ".", Content: content, Create: true}, "identify a file"},
		{WriteArgs{Path: ".", Content: content, Overwrite: true, ExpectedVersion: version}, "regular file"},
	} {
		_, err := writeFile(ws, "", tc.args)
		primitiveError(t, err, tc.message)
	}
	putPrimitiveFile(t, filepath.Join(ws, "max-size"), strings.Repeat("a", maxFileBytes), 0600)
	capVersion := readPrimitive(t, ws, ReadArgs{Path: "max-size"}).Version
	_, err := writeFile(ws, "", WriteArgs{Path: "max-size", Content: content, StartChar: new(1), ExpectedVersion: &capVersion})
	primitiveError(t, err, "result would exceed")
	if current := readPrimitive(t, ws, ReadArgs{Path: "old"}).Content; current != "abc" {
		t.Fatalf("unexpected write: %q", current)
	}
}

func testWriteFilePaths(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	require.NoError(t, os.Mkdir(ws, 0700))
	for _, tc := range []struct{ name, path, target string }{
		{"outside via relative path", "../relative.txt", filepath.Join(dir, "relative.txt")},
		{"outside via absolute path", filepath.Join(dir, "absolute.txt"), filepath.Join(dir, "absolute.txt")},
		{"configuration", "flashclaw.yaml", filepath.Join(ws, "flashclaw.yaml")},
		{"prompt", "prompts/DEFAULT.md", filepath.Join(ws, "prompts", "DEFAULT.md")},
		{"skill", "skills/note/SKILL.md", filepath.Join(ws, "skills", "note", "SKILL.md")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.MkdirAll(filepath.Dir(tc.target), 0700))
			created := writePrimitive(t, ws, WriteArgs{Path: tc.path, Create: true, Content: new("abc")})
			if !created.Created || created.Version != "ba7816bf" {
				t.Fatalf("create = %+v", created)
			}
			current := readPrimitive(t, ws, ReadArgs{Path: tc.path})
			updated := writePrimitive(t, ws, WriteArgs{Path: tc.path, Overwrite: true, Content: new("updated"), ExpectedVersion: &current.Version})
			got := readPrimitive(t, ws, ReadArgs{Path: tc.target})
			if updated.Created || got.Content != "updated" || got.Version != updated.Version || got.Version == created.Version {
				t.Fatalf("write = %+v, read = %+v", updated, got)
			}
		})
	}
}

func testWriteFileSymlinks(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	require.NoError(t, os.Mkdir(ws, 0700))
	target := filepath.Join(dir, "outside", "note.txt")
	putPrimitiveFile(t, target, "abc", 0600)
	const aliasTarget = "../outside/note.txt"
	alias := filepath.Join(ws, "alias")
	if err := os.Symlink(aliasTarget, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	version := readPrimitive(t, ws, ReadArgs{Path: "alias"}).Version
	updated := writePrimitive(t, ws, WriteArgs{Path: "alias", Overwrite: true, Content: new("updated"), ExpectedVersion: &version})
	if got := readPrimitive(t, ws, ReadArgs{Path: target}); got.Content != "updated" || updated.Version != got.Version {
		t.Fatalf("linked write = %+v, target = %+v", updated, got)
	}
	_, err := writeFile(ws, "", WriteArgs{Path: "alias", Create: true, Content: new("duplicate")})
	primitiveError(t, err, "write conflict")
	if got, err := os.Readlink(alias); err != nil || got != aliasTarget {
		t.Fatalf("alias = %q, %v", got, err)
	}

	nested := filepath.Join(dir, "outside", "nested")
	require.NoError(t, os.Mkdir(nested, 0700))
	require.NoError(t, os.Symlink(nested, filepath.Join(ws, "nested")))
	writePrimitive(t, ws, WriteArgs{Path: "nested/../note.txt", StartChar: new(1), Content: new("!"), ExpectedVersion: &updated.Version})
	if got := readPrimitive(t, ws, ReadArgs{Path: target}); got.Content != "!updated" {
		t.Fatalf("write through a linked directory and .. = %+v", got)
	}
	writePrimitive(t, ws, WriteArgs{Path: "nested/../made.txt", Create: true, Content: new("new")})
	if got := readPrimitive(t, ws, ReadArgs{Path: filepath.Join(dir, "outside", "made.txt")}); got.Content != "new" {
		t.Fatalf("create through a linked directory and .. = %+v", got)
	}

	missing := filepath.Join(dir, "missing.txt")
	dangling := filepath.Join(ws, "dangling")
	require.NoError(t, os.Symlink(missing, dangling))
	_, err = writeFile(ws, "", WriteArgs{Path: "dangling", Create: true, Content: new("new")})
	primitiveError(t, err, "write conflict")
	if _, err := writeFile(ws, "", WriteArgs{Path: "dangling", Overwrite: true, Content: new("new"), ExpectedVersion: &version}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("overwrite dangling link = %v", err)
	}
	if got, err := os.Readlink(dangling); err != nil || got != missing {
		t.Fatalf("dangling link = %q, %v", got, err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling target should remain missing: %v", err)
	}
}

func testWriteFilePermissions(t *testing.T) {
	t.Run("read-only target", func(t *testing.T) {
		ws := t.TempDir()
		target := filepath.Join(ws, "note.txt")
		putPrimitiveFile(t, target, "abc", 0400)
		if f, err := os.OpenFile(target, os.O_RDWR, 0); !errors.Is(err, os.ErrPermission) {
			require.NoError(t, err)
			_ = f.Close()
			t.Skip("the test account can open a read-only file for writing")
		}
		version := readPrimitive(t, ws, ReadArgs{Path: target}).Version
		if _, err := writeFile(ws, "", WriteArgs{Path: target, Overwrite: true, Content: new("new"), ExpectedVersion: &version}); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("write read-only target = %v", err)
		}
		if got := readPrimitive(t, ws, ReadArgs{Path: target}); got.Content != "abc" {
			t.Fatalf("read-only target was modified: %+v", got)
		}
	})
	t.Run("read-only parent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod does not remove directory write access on Windows")
		}
		ws := t.TempDir()
		target := filepath.Join(ws, "note.txt")
		putPrimitiveFile(t, target, "abc", 0600)
		require.NoError(t, os.Chmod(ws, 0500))
		t.Cleanup(func() {
			assert.NoError(t, os.Chmod(ws, 0700))
		})
		probe, err := os.CreateTemp(ws, "permission-check-")
		if !errors.Is(err, os.ErrPermission) {
			require.NoError(t, err)
			_ = probe.Close()
			t.Skip("the test account can write in a read-only directory")
		}
		version := readPrimitive(t, ws, ReadArgs{Path: target}).Version
		if _, err := writeFile(ws, "", WriteArgs{Path: target, Overwrite: true, Content: new("new"), ExpectedVersion: &version}); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("write in read-only directory = %v", err)
		}
		if got := readPrimitive(t, ws, ReadArgs{Path: target}); got.Content != "abc" {
			t.Fatalf("file in read-only directory was modified: %+v", got)
		}
	})
}

func testWriteFileConcurrentCreate(t *testing.T) {
	const workers = 8
	ws := t.TempDir()
	start := make(chan struct{})
	type outcome struct {
		content string
		value   any
		err     error
	}
	outcomes := make(chan outcome, workers)
	for i := range workers {
		go func() {
			<-start
			content := fmt.Sprintf("writer %d", i)
			value, err := writeFile(ws, "", WriteArgs{Path: "shared.txt", Create: true, Content: &content})
			outcomes <- outcome{content, value, err}
		}()
	}
	close(start)
	var winners []outcome
	for range workers {
		result := <-outcomes
		if result.err == nil {
			winners = append(winners, result)
		} else if !strings.Contains(result.err.Error(), "write conflict") {
			t.Errorf("unexpected create failure: %v", result.err)
		}
	}
	if len(winners) != 1 {
		t.Fatalf("successful creates = %d, want 1", len(winners))
	}
	winner := winners[0]
	result := winner.value.(writeResult)
	if got := readPrimitive(t, ws, ReadArgs{Path: "shared.txt"}); !result.Created || got.Content != winner.content || got.Version != result.Version {
		t.Fatalf("winning create = %+v, file = %+v", winner, got)
	}
	entries, err := os.ReadDir(ws)
	if err != nil || len(entries) != 1 {
		t.Fatalf("write temp files leaked: %v, %v", entries, err)
	}
}

func TestWorkspaceSkillListAndLoad(t *testing.T) {
	ws := t.TempDir()
	skill := func(name, content string) {
		putPrimitiveFile(t, filepath.Join(ws, "skills", name, "SKILL.md"), content, 0600)
	}
	zeta := "---\r\nname: zeta\r\ndescription: >-\r\n  First line\r\n  second line\r\nextra: ignored\r\n---\r\nPrivate instructions body 😀\r\n"
	skill("zeta", zeta)
	const alphaDescription = "Read workspace text"
	skill("alpha", "---\nname: alpha\ndescription: "+alphaDescription+"\n---\nRead text, do not execute scripts.")
	skill("bad-yaml", "---\nname: bad-yaml\ndescription: [\n---\n")
	skill("missing-key", "---\nname: missing-key\n---\n")
	skill("wrong-name", "---\nname: other\ndescription: test\n---\n")
	skill("bad-type", "---\nname: bad-type\ndescription: [not, text]\n---\n")
	skill("duplicate", "---\nname: duplicate\ndescription: one\ndescription: two\n---\n")
	skill("huge-header", "---\nname: huge-header\ndescription: "+strings.Repeat("x", maxSkillFrontmatter)+"\n---\n")
	skill("large-file", "---\nname: large-file\ndescription: should be skipped\n---\n"+strings.Repeat("x", maxFileBytes))
	got, err := discoverSkills(ws)
	require.NoError(t, err)
	list := got
	require.Len(t, list, 2, "list = %+v", list)
	if list[0].Name != "alpha" || list[0].Description != alphaDescription || list[1] != (skillSummary{"zeta", "First line second line"}) {
		t.Fatalf("list = %+v", list)
	}
	value, err := loadSkill(ws, LoadSkillArgs{Name: "zeta"})
	require.NoError(t, err)
	full := value.(textResult)
	if full.Content != zeta || full.Truncated {
		t.Fatalf("load = %+v", full)
	}
	value, err = loadSkill(ws, LoadSkillArgs{Name: "zeta", MaxChars: new(3)})
	require.NoError(t, err)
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

func TestWorkspaceSkillDiscoveryPastFormerCap(t *testing.T) {
	ws := t.TempDir()
	got, err := discoverSkills(ws)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty skills = %+v, %v", got, err)
	}
	const count = 300
	for i := range count {
		name := fmt.Sprintf("item-%03d", i)
		putPrimitiveFile(t, filepath.Join(ws, "skills", name, "SKILL.md"), "---\nname: "+name+"\ndescription: test\n---\n", 0600)
	}
	got, err = discoverSkills(ws)
	require.NoError(t, err)
	list := got
	if len(list) != count {
		t.Fatalf("skill count = %d, want %d", len(list), count)
	}
	for i := 1; i < len(list); i++ {
		if list[i-1].Name >= list[i].Name {
			t.Fatal("skill list is not sorted")
		}
	}
}

func TestWorkspaceSkillDescriptionCodePoints(t *testing.T) {
	for _, char := range []string{"猫", "🐾"} {
		for _, count := range []int{999, 1000, 1001} {
			t.Run(fmt.Sprintf("%s/%d", char, count), func(t *testing.T) {
				ws := t.TempDir()
				desc := strings.Repeat(char, count)
				putPrimitiveFile(t, filepath.Join(ws, "skills", "fixture", "SKILL.md"),
					"---\nname: fixture\ndescription: "+desc+"\n---\n", 0600)
				got, err := discoverSkills(ws)
				if err != nil || len(got) != 1 || got[0].Description != strings.Repeat(char, min(count, 1000)) {
					t.Fatalf("unexpected discovery result for %d copies of %s: %v", count, char, err)
				}
			})
		}
	}
}

func TestWorkspaceSkillDiscoveryIgnoresInvalidRoot(t *testing.T) {
	for _, kind := range []string{"regular file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			ws := t.TempDir()
			path := filepath.Join(ws, "skills")
			switch kind {
			case "regular file":
				putPrimitiveFile(t, path, "fixture", 0600)
			case "symlink":
				outside := t.TempDir()
				putPrimitiveFile(t, filepath.Join(outside, "fixture", "SKILL.md"),
					"---\nname: fixture\ndescription: External metadata.\n---\n", 0600)
				if err := os.Symlink(outside, path); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			prompt, err := WithSkillCatalog("base", New(ws), true)
			if err != nil || !strings.HasSuffix(prompt, "\n[]") {
				t.Fatalf("invalid skills path yielded prompt %q, error %v", prompt, err)
			}
			_, err = loadSkill(ws, LoadSkillArgs{Name: "fixture"})
			primitiveError(t, err, "real directories")
		})
	}
	_, err := WithSkillCatalog("base", New(filepath.Join(t.TempDir(), "missing")), true)
	primitiveError(t, err, "discover workspace skills")
}

func TestRegistryCreateRecreatesDataParents(t *testing.T) {
	workspace, data, outside := t.TempDir(), t.TempDir(), t.TempDir()
	registry := NewWithData(workspace, data)
	write := func(args WriteArgs) string {
		t.Helper()
		payload, err := json.Marshal(args)
		require.NoError(t, err)
		return registry.Execute(context.Background(), writeFileDefinition.Name, string(payload))
	}
	parent := filepath.Join(data, "reports")
	path := filepath.Join(parent, "weekly", "report.txt")
	create := WriteArgs{Path: path, Content: new("fixture"), Create: true}
	require.Contains(t, write(create), `"created":true`)
	require.NoError(t, os.RemoveAll(parent))
	for _, edit := range []WriteArgs{
		{Path: path, Content: new("replace"), Overwrite: true, ExpectedVersion: new("12345678")},
		{Path: path, Content: new("insert"), StartChar: new(1), ExpectedVersion: new("12345678")},
	} {
		require.Contains(t, write(edit), `"error"`)
		require.NoDirExists(t, parent)
	}
	require.Contains(t, write(create), `"created":true`)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "fixture", string(body))
	require.Contains(t, write(create), "create requires a missing file")

	require.Contains(t, write(WriteArgs{Path: "missing/report.txt", Content: new("fixture"), Create: true}), `"error"`)
	require.NoDirExists(t, filepath.Join(workspace, "missing"))

	require.NoError(t, os.RemoveAll(parent))
	if err := os.Symlink(outside, parent); err != nil && runtime.GOOS == "windows" {
		t.Skipf("directory symlinks unavailable: %v", err)
	} else {
		require.NoError(t, err)
	}
	require.Contains(t, write(create), "real directories")
	require.NoDirExists(t, filepath.Join(outside, "weekly"))
}
