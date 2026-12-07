package single

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"

	"flashclaw/internal/vision"
)

// OpenMedia binds image storage and file resolution to an authorized conversation.
func (s *Store) OpenMedia(root *os.Root, scope Scope) (*os.Root, *vision.ScopedStore, error) {
	if err := s.check(scope); err != nil {
		return nil, nil, err
	}
	dir := strconv.FormatInt(scope.id, 10)
	if err := root.MkdirAll(dir, 0700); err != nil {
		return nil, nil, fmt.Errorf("create conversation media directory: %w", err)
	}
	parent, err := root.Open(".")
	if err != nil {
		return nil, nil, fmt.Errorf("open media root: %w", err)
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return nil, nil, fmt.Errorf("sync media root: %w", err)
	}
	return s.openMedia(root, scope)
}

func (s *Store) openMedia(root *os.Root, scope Scope) (*os.Root, *vision.ScopedStore, error) {
	dir := strconv.FormatInt(scope.id, 10)
	info, err := root.Lstat(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect conversation media directory: %w", err)
	}
	if !info.IsDir() {
		return nil, nil, errors.New("conversation media path must be a real directory")
	}
	local, err := root.OpenRoot(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open conversation media directory: %w", err)
	}
	actual, err := local.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = local.Close()
		return nil, nil, errors.New("conversation media directory was replaced")
	}
	return local, vision.NewScopedStore(local, imageCatalog{store: s, scope: scope}), nil
}

type imageCatalog struct {
	store *Store
	scope Scope
}

func (c imageCatalog) RegisterContent(ctx context.Context, image vision.ContentRecord) error {
	if !vision.IsID(image.ID()) {
		return vision.ErrInvalidID
	}
	return changed(c.store.db.ExecContext(ctx, `INSERT INTO images
		(conversation_id,image_id,digest,format,size_bytes,width,height) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(conversation_id,image_id) DO UPDATE SET digest=excluded.digest
		WHERE images.digest=excluded.digest AND images.format=excluded.format AND images.size_bytes=excluded.size_bytes
		AND images.width=excluded.width AND images.height=excluded.height`,
		c.scope.id, image.ID(), image.Digest, strings.TrimPrefix(image.Suffix, "."), image.Size, image.Width, image.Height))
}

func (c imageCatalog) LookupContent(ctx context.Context, id string) (vision.ContentRecord, error) {
	var out vision.ContentRecord
	err := c.store.db.QueryRowContext(ctx, `SELECT digest,format,size_bytes,width,height FROM images
		WHERE conversation_id=? AND image_id=?`, c.scope.id, id).
		Scan(&out.Digest, &out.Suffix, &out.Size, &out.Width, &out.Height)
	if errors.Is(err, sql.ErrNoRows) {
		return vision.ContentRecord{}, vision.ErrImageNotFound
	}
	if err != nil {
		return vision.ContentRecord{}, fmt.Errorf("read conversation image metadata: %w", err)
	}
	out.SHA1, _, _ = strings.Cut(id, ".")
	out.Suffix = "." + out.Suffix
	return out, nil
}

func encodeImages(ctx context.Context, tx *sql.Tx, conversationID int64, ids []string) (string, error) {
	if err := checkImages(ctx, tx, conversationID, ids); err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(ids)
	return string(data), err
}

func checkImages(ctx context.Context, tx *sql.Tx, conversationID int64, ids []string) error {
	if len(ids) > maxImageRefs {
		return errors.New("too many image references")
	}
	for _, id := range ids {
		if !vision.IsID(id) {
			return vision.ErrInvalidID
		}
		var found bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM images
			WHERE conversation_id=? AND image_id=?)`, conversationID, id).Scan(&found); err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("image %q: %w", id, vision.ErrImageNotFound)
		}
	}
	return nil
}

type MediaPart struct {
	MessageKey                string
	Part                      int
	Kind                      string
	ImageID, FileRef, Caption *string
}

// SaveMedia validates ordered members and commits them as a group. The adapter
// supplies the complete bundle after applying the channel's admission rules.
func (s *Store) SaveMedia(ctx context.Context, scope Scope, mediaRoot *os.Root, group *string, parts []MediaPart) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if len(parts) == 0 || len(parts) > 10 {
		return errors.New("invalid media bundle size")
	}
	bundle := "message:" + parts[0].MessageKey
	if group != nil {
		if *group == "" || len(*group) > 128 {
			return errors.New("invalid native group key")
		}
		bundle = "group:" + *group
	}
	if err := s.checkMediaFiles(scope, mediaRoot, parts); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbound_media
			WHERE conversation_id=? AND bundle_key=?)`, scope.id, bundle).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrConflict
		}
		for order, part := range parts {
			if part.MessageKey == "" || (group == nil && part.MessageKey != parts[0].MessageKey) {
				return errors.New("invalid media message key")
			}
			if group != nil {
				if (parts[0].Kind == "document") != (part.Kind == "document") || part.Kind == "video_note" || part.Kind == "voice" {
					return errors.New("incompatible media bundle members")
				}
			}

			var existingBundle string
			err := tx.QueryRowContext(ctx, `SELECT bundle_key FROM inbound_media
				WHERE conversation_id=? AND external_message_key=? LIMIT 1`, scope.id, part.MessageKey).Scan(&existingBundle)
			if err == nil && existingBundle != bundle {
				return ErrConflict
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO inbound_media
				(conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,file_ref,caption)
				VALUES(?,?,?,?,?,?,?,?,?)`, scope.id, part.MessageKey, part.Part, bundle, order, part.Kind,
				part.ImageID, part.FileRef, part.Caption); err != nil {
				return fmt.Errorf("save media member: %w", err)
			}
		}
		return nil
	})
}

func (s *Store) checkMediaFiles(scope Scope, mediaRoot *os.Root, parts []MediaPart) error {
	var local *os.Root
	defer func() {
		if local != nil {
			_ = local.Close()
		}
	}()
	for _, part := range parts {
		if part.FileRef == nil {
			continue
		}
		if mediaRoot == nil {
			return errors.New("conversation media root unavailable")
		}
		if local == nil {
			var err error
			local, _, err = s.openMedia(mediaRoot, scope)
			if err != nil {
				return err
			}
		}
		file, err := openMediaFile(local, *part.FileRef)
		if err != nil {
			return err
		}
		if err := errors.Join(file.Sync(), file.Close()); err != nil {
			return fmt.Errorf("sync conversation media file: %w", err)
		}
		for dir := path.Dir(*part.FileRef); ; dir = path.Dir(dir) {
			parent, err := local.Open(dir)
			if err != nil {
				return fmt.Errorf("open conversation media file directory: %w", err)
			}
			if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
				return fmt.Errorf("sync conversation media file directory: %w", err)
			}
			if dir == "." {
				break
			}
		}
	}
	return nil
}

func openMediaFile(root *os.Root, ref string) (*os.File, error) {
	if !fs.ValidPath(ref) || ref == "." || strings.ContainsAny(ref, ":\\\x00") {
		return nil, errors.New("invalid conversation media file reference")
	}
	file, err := root.OpenFile(ref, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open conversation media file: %w", err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("conversation media file must be regular")
	}
	return file, nil
}

// OpenAttachment resolves a registered non-image member by its native message.
func (s *Store) OpenAttachment(ctx context.Context, scope Scope, mediaRoot *os.Root, message string, part int) (*os.File, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if mediaRoot == nil {
		return nil, errors.New("conversation media root unavailable")
	}
	var ref string
	err := s.db.QueryRowContext(ctx, `SELECT file_ref FROM inbound_media
		WHERE conversation_id=? AND external_message_key=? AND part_no=? AND file_ref IS NOT NULL`,
		scope.id, message, part).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read conversation media file reference: %w", err)
	}
	local, _, err := s.openMedia(mediaRoot, scope)
	if err != nil {
		return nil, err
	}
	defer local.Close()
	return openMediaFile(local, ref)
}

func (s *Store) MediaByMessage(ctx context.Context, scope Scope, message string) ([]MediaPart, error) {
	_, parts, err := s.mediaBundle(ctx, scope, message, "")
	return parts, err
}

func (s *Store) mediaBundle(ctx context.Context, scope Scope, message, group string) (string, []MediaPart, error) {
	if err := s.check(scope); err != nil {
		return "", nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bundle_key,external_message_key,part_no,media_kind,image_id,file_ref,caption
  FROM inbound_media WHERE conversation_id=? AND
  ((?<>'' AND bundle_key=?) OR (?='' AND bundle_key IN
  (SELECT bundle_key FROM inbound_media WHERE conversation_id=? AND external_message_key=?)))
  ORDER BY bundle_order`, scope.id, group, "group:"+group, group, scope.id, message)
	if err != nil {
		return "", nil, fmt.Errorf("load conversation media bundle: %w", err)
	}
	defer rows.Close()
	var parts []MediaPart
	var bundle string
	for rows.Next() {
		var part MediaPart
		if err := rows.Scan(&bundle, &part.MessageKey, &part.Part, &part.Kind, &part.ImageID, &part.FileRef, &part.Caption); err != nil {
			return "", nil, err
		}
		parts = append(parts, part)
	}
	return bundle, parts, rows.Err()
}

// Replay reads a history page and resolves each native image in step order.
// The visitor is called outside the database transaction. No page is returned
// when a referenced file is unavailable. Callers should discard visitor output
// on error.
func (s *Store) Replay(ctx context.Context, scope Scope, mediaRoot *os.Root, after, through int64, limit int,
	visit func(turnID, stepSeq int64, callPosition int, id string, img vision.Image)) ([]Turn, error) {
	turns, err := s.History(ctx, scope, after, through, limit)
	if err != nil {
		return nil, err
	}
	var root *os.Root
	var media *vision.ScopedStore
	defer func() {
		if root != nil {
			_ = root.Close()
		}
	}()
	load := func(turnID, seq int64, position int, ids []string) error {
		for _, id := range ids {
			if media == nil {
				if mediaRoot == nil {
					return errors.New("conversation media root unavailable")
				}
				var err error
				root, media, err = s.openMedia(mediaRoot, scope)
				if err != nil {
					return fmt.Errorf("open replay media directory: %w", err)
				}
			}
			img, err := media.Get(ctx, id)
			if err != nil {
				return fmt.Errorf("replay turn %d step %d: %w", turnID, seq, err)
			}
			if visit != nil {
				visit(turnID, seq, position, id, img)
			}
		}
		return nil
	}
	for _, turn := range turns {
		for _, step := range turn.Steps {
			if err := load(turn.ID, step.Sequence, -1, step.ImageIDs); err != nil {
				return nil, err
			}
			for position, call := range step.Calls {
				if err := load(turn.ID, step.Sequence, position, call.ImageIDs); err != nil {
					return nil, err
				}
			}
		}
	}
	return turns, nil
}

// HasMedia reports whether restoring the database requires its media directory.
func (s *Store) HasMedia(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM images
		UNION ALL SELECT 1 FROM inbound_media WHERE file_ref IS NOT NULL)`).Scan(&exists)
	return exists, err
}
