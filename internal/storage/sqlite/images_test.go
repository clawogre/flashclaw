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

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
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

func TestTakeModelImagesUsesStoredAndLegacyRasterDimensions(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, filepath.Join(dir, "db", "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := vision.NewStore(dir, db)
	var source bytes.Buffer
	if err := png.Encode(&source, image.NewGray(image.Rect(0, 0, 10_240, 40))); err != nil {
		t.Fatal(err)
	}
	id, err := store.Put(ctx, &source)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&source, image.NewGray(image.Rect(0, 0, 12, 5))); err != nil {
		t.Fatal(err)
	}
	legacy, err := vision.Read(&source)
	if err != nil {
		t.Fatal(err)
	}
	if w, h := legacy.Dimensions(); w != 12 || h != 5 {
		t.Fatalf("legacy raster dimensions = %dx%d", w, h)
	}
	ctx = conversation.WithModelImage(conversation.WithImageStore(ctx, store), legacy)
	clean, parts, err := conversation.TakeModelImages(ctx, []conversation.Message{
		{Role: "user", ImageIDs: []string{id}},
		{Role: "user", Content: "image://" + id},
		{Role: "user", ImageIDs: []string{id}},
	})
	if err != nil || len(parts) != 2 || len(parts[0]) != 1 || len(parts[2]) != 2 || parts[0][0] != parts[2][0] {
		t.Fatalf("unexpected request image parts: %v", err)
	}
	if w, h := parts[0][0].Dimensions(); w != 8192 || h != 32 || !strings.HasPrefix(parts[0][0].DataURL(), "data:image/webp;base64,") {
		t.Fatalf("stored raster dimensions = %dx%d, expected resized WebP", w, h)
	}
	if w, h := parts[2][1].Dimensions(); w != 12 || h != 5 || parts[2][1].DataURL() != legacy.DataURL() {
		t.Fatalf("legacy resolved dimensions = %dx%d or URL changed", w, h)
	}
	if _, url, err := conversation.TakeModelImageURL(clean, nil); err != nil || url != "" {
		t.Fatalf("legacy image remained in downstream context: %v", err)
	}
	record, err := store.Metadata(ctx, id)
	if err != nil || record.UseCount != 1 || record.Original.Width != 10_240 || record.Stored.Width != 8192 {
		t.Fatalf("expected one counted read with distinct original and stored dimensions: %+v, %v", record, err)
	}
}
