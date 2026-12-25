package sqlite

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

	"flashclaw/internal/storage/sqlite/db"
	"flashclaw/internal/vision"
)

// MediaRoots holds the shared data root and an optional legacy attachment root.
type MediaRoots struct {
	Images      *os.Root
	Attachments *os.Root
}

// OpenMedia binds image storage and file resolution to an authorized conversation.
func (s *Store) OpenMedia(roots MediaRoots, scope Scope) (*os.Root, *vision.ScopedStore, error) {
	if err := s.check(scope); err != nil {
		return nil, nil, err
	}
	if roots.Images == nil {
		return nil, nil, errors.New("conversation data root unavailable")
	}
	local, err := openMediaDirectory(roots.Attachments, scope)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	return local, s.scopedImages(roots.Images, local, scope), nil
}

func (s *Store) scopedImages(root, previous *os.Root, scope Scope) *vision.ScopedStore {
	return vision.NewScopedStore(root, previous, imageCatalog{store: s, scope: scope})
}

func openMediaDirectory(root *os.Root, scope Scope) (*os.Root, error) {
	if root == nil {
		return nil, os.ErrNotExist
	}
	return openMediaChild(root, strconv.FormatInt(scope.id, 10))
}

func openMediaChild(root *os.Root, dir string) (*os.Root, error) {
	info, err := root.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("inspect conversation media directory: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("conversation media path must be a real directory")
	}
	local, err := root.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open conversation media directory: %w", err)
	}
	actual, err := local.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = local.Close()
		return nil, errors.New("conversation media directory was replaced")
	}
	return local, nil
}

type imageCatalog struct {
	store *Store
	scope Scope
}

func (c imageCatalog) RegisterContent(ctx context.Context, image vision.ContentRecord) error {
	if !vision.IsID(image.ID()) {
		return vision.ErrInvalidID
	}
	if !vision.WithinStoredLimits(image.Size, int64(image.Width), int64(image.Height)) {
		return vision.ErrImageMismatch
	}
	return changed(c.store.queries.RegisterImage(ctx, db.RegisterImageParams{
		ConversationID: c.scope.id, ImageID: image.ID(), Digest: image.Digest, Format: strings.TrimPrefix(image.Suffix, "."),
		SizeBytes: image.Size, Width: int64(image.Width), Height: int64(image.Height),
	}))
}

func (c imageCatalog) LookupContent(ctx context.Context, id string) (vision.ContentRecord, error) {
	row, err := c.store.queries.GetImage(ctx, db.GetImageParams{ConversationID: c.scope.id, ImageID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return vision.ContentRecord{}, vision.ErrImageNotFound
	}
	if err != nil {
		return vision.ContentRecord{}, fmt.Errorf("read conversation image metadata: %w", err)
	}
	if !vision.WithinStoredLimits(row.SizeBytes, row.Width, row.Height) {
		return vision.ContentRecord{}, vision.ErrImageMismatch
	}
	sha1, _, _ := strings.Cut(id, ".")
	return vision.ContentRecord{
		Digest: row.Digest,
		SHA1:   sha1, Suffix: "." + row.Format, Size: row.SizeBytes, Width: int(row.Width), Height: int(row.Height),
	}, nil
}

func encodeImages(ctx context.Context, q *db.Queries, conversationID int64, ids []string) (string, error) {
	if err := checkImages(ctx, q, conversationID, ids); err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(ids)
	return string(data), err
}

func checkImages(ctx context.Context, q *db.Queries, conversationID int64, ids []string) error {
	if len(ids) > maxImageRefs {
		return errors.New("too many image references")
	}
	for _, id := range ids {
		if !vision.IsID(id) {
			return vision.ErrInvalidID
		}
		found, err := q.HasImage(ctx, db.HasImageParams{ConversationID: conversationID, ImageID: id})
		if err != nil {
			return err
		}
		if found == 0 {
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
	if err := s.checkMediaFiles(scope, mediaRoot, parts); err != nil {
		return err
	}
	return s.saveMedia(ctx, scope, group, parts)
}

// A removed file must never let a subsequent upload reuse its registered path.
func checkSharedInboundRef(ctx context.Context, q *db.Queries, ref string) error {
	exists, err := q.HasSharedInboundRef(ctx, db.HasSharedInboundRefParams{
		TaggedRef: sharedFilePrefix + ref, PlainRef: ref,
	})
	if err != nil {
		return fmt.Errorf("check shared attachment reference: %w", err)
	}
	if exists != 0 {
		return fs.ErrExist
	}
	return nil
}

func (s *Store) saveMedia(ctx context.Context, scope Scope, group *string, parts []MediaPart) error {
	return s.saveMediaParts(ctx, scope, group, parts, false)
}

// Telegram can deliver additional members after the first part of an album was sent.
func (s *Store) saveMediaParts(ctx context.Context, scope Scope, group *string, parts []MediaPart, extend bool) error {
	bundle := "message:" + parts[0].MessageKey
	if group != nil {
		if *group == "" || len(*group) > 128 {
			return errors.New("invalid native group key")
		}
		bundle = "group:" + *group
	}
	return s.write(ctx, func(q *db.Queries) error {
		exists, err := q.HasMediaBundle(ctx, db.HasMediaBundleParams{ConversationID: scope.id, BundleKey: bundle})
		if err != nil {
			return err
		}
		offset := 0
		if exists != 0 {
			if !extend || group == nil {
				return ErrConflict
			}
			prior, err := q.ListMediaBundle(ctx, db.ListMediaBundleParams{ConversationID: scope.id, GroupKey: *group, BundleKey: bundle})
			if err != nil {
				return err
			}
			offset = len(prior)
			if offset == 0 || offset+len(parts) > 10 || (prior[0].MediaKind == "document") != (parts[0].Kind == "document") {
				return ErrConflict
			}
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

			existingBundle, err := q.FindMessageBundle(ctx, db.FindMessageBundleParams{ConversationID: scope.id, ExternalMessageKey: part.MessageKey})
			if err == nil && existingBundle != bundle {
				return ErrConflict
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if part.FileRef != nil {
				if ref, shared := strings.CutPrefix(*part.FileRef, sharedFilePrefix); shared {
					if err := checkSharedInboundRef(ctx, q, ref); err != nil {
						return err
					}
				}
			}
			if err := q.InsertMediaPart(ctx, db.InsertMediaPartParams{
				ConversationID: scope.id, ExternalMessageKey: part.MessageKey, PartNo: part.Part,
				BundleKey: bundle, BundleOrder: int64(offset + order), MediaKind: part.Kind,
				ImageID: nullString(part.ImageID), FileRef: nullString(part.FileRef), Caption: nullString(part.Caption),
			}); err != nil {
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
			local, err = openMediaDirectory(mediaRoot, scope)
			if err != nil {
				return err
			}
		}
		if err := syncMediaFile(local, *part.FileRef, false); err != nil {
			return err
		}
	}
	return nil
}

func syncMediaFile(root *os.Root, ref string, inbound bool) error {
	open := openMediaFile
	if inbound {
		open = openInboundFile
	}
	file, err := open(root, ref)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return fmt.Errorf("sync media file: %w", err)
	}
	for dir := path.Dir(ref); ; dir = path.Dir(dir) {
		parent, err := root.Open(dir)
		if err != nil {
			return fmt.Errorf("open media file directory: %w", err)
		}
		if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
			return fmt.Errorf("sync media file directory: %w", err)
		}
		if dir == "." {
			return nil
		}
	}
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

// openInboundFile checks every directory before trusting a registered inbound path.
func openInboundFile(root *os.Root, ref string) (*os.File, error) {
	dirs, ok := strings.CutPrefix(ref, "media/inbound/")
	stamp, name, split := strings.Cut(dirs, "/")
	if !ok || !split || !fs.ValidPath(ref) || strings.Contains(name, "/") {
		return nil, ErrNotFound
	}
	for _, part := range []string{"media", "inbound", stamp} {
		child, err := openMediaChild(root, part)
		if err != nil {
			return nil, err
		}
		defer child.Close()
		root = child
	}
	f, err := openMediaFile(root, name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		_ = f.Close()
		return nil, errors.New("inbound attachment is empty or unavailable")
	}
	return f, nil
}

// OpenAttachment resolves a registered non-image member by its native message.
func (s *Store) OpenAttachment(ctx context.Context, scope Scope, mediaRoot *os.Root, message string, part int) (*os.File, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if mediaRoot == nil {
		return nil, errors.New("conversation media root unavailable")
	}
	ref, err := s.attachmentRef(ctx, scope, message, part)
	if err != nil {
		return nil, err
	}
	local, err := openMediaDirectory(mediaRoot, scope)
	if err != nil {
		return nil, err
	}
	defer local.Close()
	return openMediaFile(local, ref)
}

func (s *Store) attachmentRef(ctx context.Context, scope Scope, message string, part int) (string, error) {
	ref, err := s.queries.GetAttachmentRef(ctx, db.GetAttachmentRefParams{
		ConversationID: scope.id, ExternalMessageKey: message, PartNo: part,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read conversation media file reference: %w", err)
	}
	return ref, nil
}

func (s *Store) MediaByMessage(ctx context.Context, scope Scope, message string) ([]MediaPart, error) {
	_, parts, err := s.mediaBundle(ctx, scope, message, "")
	return parts, err
}

func (s *Store) mediaBundle(ctx context.Context, scope Scope, message, group string) (string, []MediaPart, error) {
	if err := s.check(scope); err != nil {
		return "", nil, err
	}
	rows, err := s.queries.ListMediaBundle(ctx, db.ListMediaBundleParams{
		ConversationID: scope.id, GroupKey: group, BundleKey: "group:" + group, ExternalMessageKey: message,
	})
	if err != nil {
		return "", nil, fmt.Errorf("load conversation media bundle: %w", err)
	}
	var parts []MediaPart
	var bundle string
	for _, row := range rows {
		bundle = row.BundleKey
		parts = append(parts, MediaPart{
			MessageKey: row.ExternalMessageKey, Part: row.PartNo, Kind: row.MediaKind,
			ImageID: stringPointer(row.ImageID), FileRef: stringPointer(row.FileRef), Caption: stringPointer(row.Caption),
		})
	}
	return bundle, parts, nil
}

// Replay reads a history page and resolves each native image in step order.
// The visitor is called outside the database transaction. No page is returned
// when a referenced file is unavailable. Callers should discard visitor output
// on error.
func (s *Store) Replay(ctx context.Context, scope Scope, roots MediaRoots, after, through int64, limit int,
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
				if roots.Images == nil {
					return errors.New("conversation media roots unavailable")
				}
				var err error
				root, err = openMediaDirectory(roots.Attachments, scope)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("open replay media directory: %w", err)
				}
				media = s.scopedImages(roots.Images, root, scope)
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

// HasAttachments reports whether ordinary files need the conversation media root.
func (s *Store) HasAttachments(ctx context.Context) (bool, error) {
	exists, err := s.queries.HasAttachments(ctx)
	return exists != 0, err
}
