package vision

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
)

// Storage is the image API used by turn assembly and tools.
type Storage interface {
	Put(context.Context, io.Reader) (string, error)
	PutWithPreparation(context.Context, io.Reader, func(context.Context) error) (string, error)
	Get(context.Context, string) (Image, error)
	CheckStored(context.Context, string) error
}

type ContentRecord struct {
	Metadata
	Digest string
}

type ScopedCatalog interface {
	RegisterContent(context.Context, ContentRecord) error
	LookupContent(context.Context, string) (ContentRecord, error)
}

// ScopedStore shares file storage but authorizes each lookup through its conversation catalog.
type ScopedStore struct {
	root     *os.Root
	previous *os.Root
	catalog  ScopedCatalog
}

// previous is the conversation-local file root used by the initial single-database release.
func NewScopedStore(root, previous *os.Root, catalog ScopedCatalog) *ScopedStore {
	return &ScopedStore{root: root, previous: previous, catalog: catalog}
}

func (s *ScopedStore) Put(ctx context.Context, source io.Reader) (string, error) {
	return s.PutWithPreparation(ctx, source, nil)
}

func (s *ScopedStore) PutWithPreparation(ctx context.Context, source io.Reader, prepareWrite func(context.Context) error) (string, error) {
	img, err := prepareImage(ctx, source)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if prepareWrite != nil {
		if err := prepareWrite(ctx); err != nil {
			return "", err
		}
	}
	id := img.stored.ID()
	digest := fmt.Sprintf("%x", sha256.Sum256(img.body))
	if err := publishImage(s.root, id, img.body); err != nil {
		return "", fmt.Errorf("publish conversation image: %w", err)
	}
	if err := s.catalog.RegisterContent(ctx, ContentRecord{Metadata: img.stored, Digest: digest}); err != nil {
		return "", fmt.Errorf("register conversation image: %w", err)
	}
	return id, nil
}

func (s *ScopedStore) Get(ctx context.Context, id string) (Image, error) {
	if !IsID(id) {
		return Image{}, ErrInvalidID
	}
	rec, err := s.catalog.LookupContent(ctx, id)
	if err != nil {
		return Image{}, err
	}
	if rec.ID() != id || !validDigest(rec.Digest) {
		return Image{}, ErrImageMismatch
	}
	body, err := readStoredFile(s.root, imagePath(id), rec.Size)
	if errors.Is(err, os.ErrNotExist) && s.previous != nil {
		body, err = readStoredFile(s.previous, imagePath(rec.Digest+rec.Suffix), rec.Size)
	}
	if err != nil {
		return Image{}, fmt.Errorf("read conversation image %q: %w", id, err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(body)) != rec.Digest || imageSHA1(body) != rec.SHA1 {
		return Image{}, ErrImageMismatch
	}
	return Image{mediaType: mimeForSuffix(rec.Suffix), data: body, width: rec.Width, height: rec.Height}, nil
}

func validDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, digit := range digest {
		if (digit < '0' || digit > '9') && (digit < 'a' || digit > 'f') {
			return false
		}
	}
	return true
}

func (s *ScopedStore) CheckStored(ctx context.Context, id string) error {
	_, err := s.Get(ctx, id)
	return err
}
