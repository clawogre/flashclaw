package sqlite

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestImageStorePersistsFirstOriginalAndCountsSuccessfulReads(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "db", "history.sqlite3")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := vision.NewStore(dir, db)
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 12, 5))); err != nil {
		t.Fatal(err)
	}
	original := b.Bytes()
	id, err := store.Put(ctx, bytes.NewReader(original))
	if err != nil || id != fmt.Sprintf("%x.png", sha1.Sum(original)) {
		t.Fatalf("put: %s, %v", id, err)
	}
	file := filepath.Join(dir, "image", id[:2], id)
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("read stored original: %v", err)
	}
	first, err := store.Metadata(ctx, id)
	if err != nil || first.Original != first.Stored || first.CreatedAt.IsZero() || first.UseCount != 0 || !first.LastUsedAt.IsZero() {
		t.Fatalf("new metadata: %+v, %v", first, err)
	}
	alt := first
	alt.Original.SHA1 = strings.Repeat("a", 40)
	alt.Original.Width++
	alt.CreatedAt = alt.CreatedAt.AddDate(0, 0, 1)
	if err := db.RegisterImage(ctx, alt); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store = vision.NewStore(dir, db)
	img, err := store.Get(ctx, id)
	if err != nil || img.DataURL() != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(original) {
		t.Fatalf("get after reopening: %v", err)
	}
	used, err := store.Metadata(ctx, id)
	if err != nil || used.UseCount != 1 || used.LastUsedAt.IsZero() || used.Original != first.Original || used.CreatedAt != first.CreatedAt {
		t.Fatalf("updated metadata: %+v, %v", used, err)
	}
	duplicate, err := store.Put(ctx, bytes.NewReader(original))
	if err != nil || duplicate != id {
		t.Fatalf("duplicate: %s, %v", duplicate, err)
	}
	bad := bytes.Clone(original)
	bad[len(bad)-1] ^= 1
	if err := os.WriteFile(file, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, id); !errors.Is(err, vision.ErrImageMismatch) {
		t.Fatalf("retrieved changed content: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, id); err == nil {
		t.Fatal("retrieved missing file")
	}
	if _, err := store.Get(ctx, "../../private.png"); !errors.Is(err, vision.ErrInvalidID) {
		t.Fatalf("invalid ID: %v", err)
	}
	after, err := store.Metadata(ctx, id)
	if err != nil || after != used {
		t.Fatalf("metadata changed on duplicate admission or failed reads: %+v, %v", after, err)
	}
}
