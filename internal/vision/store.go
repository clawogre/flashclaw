package vision

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"flashclaw/internal/staging"
)

var (
	ErrImageStoreUnavailable = errors.New("image store unavailable")
	ErrInvalidID             = errors.New("invalid image ID")
	ErrImageNotFound         = errors.New("image ID not found")
	ErrImageMismatch         = errors.New("stored image does not match its identifier or metadata")
)

// Record pairs a content ID with the metadata of its first admitted original.
type Record struct {
	Stored     Metadata
	Original   Metadata
	CreatedAt  time.Time
	UseCount   int64
	LastUsedAt time.Time
}

type Catalog interface {
	RegisterImage(context.Context, Record) error
	ImageRecord(context.Context, string) (Record, error)
	RecordImageUse(context.Context, string, time.Time) error
}

// Store keeps Base64 out of SQLite. Only Store.Get is a counted content read;
// metadata lookups and upload deduplication aren't uses of a reference.
type Store struct {
	dataDir string
	catalog Catalog
}

func NewStore(dataDir string, catalog Catalog) *Store {
	return &Store{dataDir: dataDir, catalog: catalog}
}

func IsID(id string) bool {
	hash, suffix, ok := strings.Cut(id, ".")
	if !ok || len(hash) != 40 || mimeForSuffix("."+suffix) == "" || hash != strings.ToLower(hash) {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func (s *Store) Metadata(ctx context.Context, id string) (Record, error) {
	if !IsID(id) {
		return Record{}, ErrInvalidID
	}
	rec, err := s.catalog.ImageRecord(ctx, id)
	if err != nil {
		return Record{}, fmt.Errorf("look up image metadata: %w", err)
	}
	m := rec.Stored
	if m.ID() != id || m.Size <= 0 || m.Size > MaxStoredBytes || m.Width <= 0 || m.Width > MaxStoredSide || m.Height <= 0 || m.Height > MaxStoredSide || m.Width*m.Height > MaxStoredPixels {
		return Record{}, ErrImageMismatch
	}
	return rec, nil
}

func (s *Store) Put(ctx context.Context, source io.Reader) (string, error) {
	return s.PutWithPreparation(ctx, source, nil)
}

// PutWithPreparation runs prepareWrite after image validation and before publishing.
func (s *Store) PutWithPreparation(ctx context.Context, source io.Reader, prepareWrite func(context.Context) error) (string, error) {
	img, err := prepareImage(ctx, source)
	if err != nil {
		return "", err
	}
	if prepareWrite != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := prepareWrite(ctx); err != nil {
			return "", fmt.Errorf("%w: prepare image write: %w", ErrImageStoreUnavailable, err)
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	root, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return "", fmt.Errorf("%w: open image data directory: %w", ErrImageStoreUnavailable, err)
	}
	defer root.Close()
	id := img.stored.ID()
	if err := publishImage(root, id, img.body); err != nil {
		return "", fmt.Errorf("%w: store image file: %w", ErrImageStoreUnavailable, err)
	}
	if err := s.catalog.RegisterImage(ctx, Record{Stored: img.stored, Original: img.original, CreatedAt: time.Now().UTC()}); err != nil {
		// A retry can register the already published bytes without replacing
		// them. An unregistered file cannot be retrieved by ID.
		return "", fmt.Errorf("%w: register image metadata: %w", ErrImageStoreUnavailable, err)
	}
	return id, nil
}

func (s *Store) Get(ctx context.Context, id string) (Image, error) {
	img, err := s.loadStored(ctx, id)
	if err != nil {
		return Image{}, err
	}
	if err := s.catalog.RecordImageUse(ctx, id, time.Now().UTC()); err != nil {
		return Image{}, fmt.Errorf("%w: record image retrieval: %w", ErrImageStoreUnavailable, err)
	}
	return img, nil
}

// CheckStored verifies availability without recording an inference read.
func (s *Store) CheckStored(ctx context.Context, id string) error {
	_, err := s.loadStored(ctx, id)
	return err
}

func (s *Store) loadStored(ctx context.Context, id string) (Image, error) {
	rec, err := s.Metadata(ctx, id)
	if err != nil {
		return Image{}, err
	}
	root, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return Image{}, fmt.Errorf("%w: open image data directory: %w", ErrImageStoreUnavailable, err)
	}
	defer root.Close()
	body, err := readStoredFile(root, imagePath(id), rec.Stored.Size)
	if err != nil {
		return Image{}, fmt.Errorf("%w: read image file: %w", ErrImageStoreUnavailable, err)
	}
	if imageSHA1(body) != rec.Stored.SHA1 {
		return Image{}, ErrImageMismatch
	}
	return Image{mediaType: mimeForSuffix(rec.Stored.Suffix), data: body, width: rec.Stored.Width, height: rec.Stored.Height}, nil
}

func imagePath(id string) string { return filepath.Join("image", id[:2], id) }

func readStoredFile(root *os.Root, path string, size int64) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, ErrImageMismatch
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, actual) || actual.Size() != size {
		return nil, ErrImageMismatch
	}
	body, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != size {
		return nil, ErrImageMismatch
	}
	return body, nil
}

func publishImage(root *os.Root, id string, body []byte) error {
	path := imagePath(id)
	shard := filepath.Dir(path)
	if err := root.MkdirAll(shard, 0700); err != nil {
		return err
	}
	if _, err := root.Lstat(path); err == nil {
		return confirmExistingImage(root, path, body)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := staging.Create()
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	dir, err := root.OpenRoot(shard)
	if err != nil {
		return err
	}
	defer dir.Close()
	published, err := staging.Publish(f.Name(), dir, id, 0600, false)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return confirmExistingImage(root, path, body)
		}
		return err
	}
	if err := published.Close(); err != nil {
		return err
	}
	return syncImageDirectories(root, shard)
}

func confirmExistingImage(root *os.Root, path string, body []byte) error {
	existing, err := readStoredFile(root, path, int64(len(body)))
	if err != nil {
		return err
	}
	// Compare full content, not SHA-1 alone; never overwrite an existing ID.
	if !bytes.Equal(existing, body) {
		return ErrImageMismatch
	}
	return syncImageDirectories(root, filepath.Dir(path))
}

func syncImageDirectories(root *os.Root, shard string) error {
	for _, path := range []string{shard, "image", "."} {
		dir, err := root.Open(path)
		if err != nil {
			return err
		}
		err = dir.Sync()
		if closeErr := dir.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}
