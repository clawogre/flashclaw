package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/vision"
)

// Channels binds the service's serial channel workers to a shared database and
// media roots. The caller keeps the database and roots open until workers stop.
type Channels struct {
	store            *Store
	roots            MediaRoots
	runTickerCommand conversation.TickerCommandRunner
	workspaceDir     string
	incognitoBase    func(channel string) string

	mu              sync.Mutex
	recovered       map[Scope]bool
	connections     map[string]connectionGrant
	connectionReady chan struct{}
	promptChanged   chan struct{}
	memoryPlatforms int
	excludeMemory   bool
}

type ChannelOption func(*Channels)

func WithTickerCommandRunner(run conversation.TickerCommandRunner) ChannelOption {
	return func(c *Channels) { c.runTickerCommand = run }
}

func NewChannels(store *Store, roots MediaRoots, options ...ChannelOption) *Channels {
	c := &Channels{store: store, roots: roots, recovered: make(map[Scope]bool), promptChanged: make(chan struct{})}
	for _, option := range options {
		option(c)
	}
	return c
}

type ChannelSession struct {
	History  *TextHistory
	Key      conversation.Key
	Session  *conversation.Session
	Images   vision.Storage
	legacy   *os.Root
	dataRoot *os.Root
}

// Bind must run in the worker that serializes turns for this native identity.
func (c *Channels) Bind(ctx context.Context, identity Identity, displayName *string, key conversation.Key, model conversation.Model, authorize Authorize, memoryExcluded bool) (*ChannelSession, error) {
	if c == nil || c.store == nil || c.roots.Images == nil {
		return nil, errors.New("shared conversation storage unavailable")
	}
	history, err := c.store.BindTextHistory(ctx, identity, displayName, key, authorize, memoryExcluded || c.excludeMemory)
	if err != nil {
		return nil, err
	}
	return c.openSession(ctx, history, key, model)
}

// BindExisting opens a worker wake from its authorized native identity.
func (c *Channels) BindExisting(ctx context.Context, identity Identity, key conversation.Key, model conversation.Model, authorize Authorize) (*ChannelSession, error) {
	if c == nil || c.store == nil || c.roots.Images == nil {
		return nil, errors.New("shared conversation storage unavailable")
	}
	scope, err := c.store.Lookup(ctx, identity, authorize)
	if err != nil {
		return nil, err
	}
	history := &TextHistory{store: c.store, scope: scope, key: key, identity: identity, authorize: authorize, excluded: c.excludeMemory}
	return c.openSession(ctx, history, key, model)
}

func (c *Channels) openSession(ctx context.Context, history *TextHistory, key conversation.Key, model conversation.Model) (*ChannelSession, error) {
	history.runTickerCommand = c.runTickerCommand
	history.workspaceDir, history.incognitoBase = c.workspaceDir, c.incognitoBase
	history.promptChanged = c.promptSelectionSignal
	if key == (conversation.Key{}) {
		// Feishu needs a local engine key only. Authorization uses native IDs.
		id := history.scope.ID()
		if int64(int(id)) != id || id > 1<<31-1 {
			return nil, fmt.Errorf("feishu conversation key out of range")
		}
		key.ThreadID = -int(id)
		history.key = key
	}
	if err := c.recover(ctx, history.scope); err != nil {
		return nil, fmt.Errorf("recover channel session: %w", err)
	}
	root, images, err := c.OpenMedia(history.scope)
	if err != nil {
		return nil, err
	}
	return &ChannelSession{
		History: history, Key: key, Session: conversation.New(model, history, key),
		Images: channelImages{history: history, storage: images}, legacy: root, dataRoot: c.roots.Images,
	}, nil
}

// OpenMedia opens files for a scope already authorized by the caller.
func (c *Channels) OpenMedia(scope Scope) (*os.Root, *vision.ScopedStore, error) {
	return c.store.OpenMedia(c.roots, scope)
}

func (c *Channels) recover(ctx context.Context, scope Scope) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recovered[scope] {
		return nil
	}
	if err := c.store.Recover(ctx, scope, time.Now()); err != nil {
		return err
	}
	c.recovered[scope] = true
	return nil
}

type channelImages struct {
	history *TextHistory
	storage vision.Storage
}

func (s channelImages) Put(ctx context.Context, source io.Reader) (string, error) {
	return s.PutWithPreparation(ctx, source, nil)
}

func (s channelImages) PutWithPreparation(ctx context.Context, source io.Reader, prepare func(context.Context) error) (string, error) {
	if err := s.history.check(ctx, s.history.key); err != nil {
		return "", err
	}
	return s.storage.PutWithPreparation(ctx, source, func(ctx context.Context) error {
		if err := s.history.check(ctx, s.history.key); err != nil {
			return err
		}
		if prepare != nil {
			return prepare(ctx)
		}
		return nil
	})
}

func (s channelImages) Get(ctx context.Context, id string) (vision.Image, error) {
	if err := s.history.check(ctx, s.history.key); err != nil {
		return vision.Image{}, err
	}
	return s.storage.Get(ctx, id)
}

func (s channelImages) CheckStored(ctx context.Context, id string) error {
	_, err := s.Get(ctx, id)
	return err
}

// Close releases the optional legacy conversation directory.
func (s *ChannelSession) Close() error {
	if s.legacy == nil {
		return nil
	}
	return s.legacy.Close()
}

// DataDirectory is the configured shared data root for this session.
func (s *ChannelSession) DataDirectory() string { return s.dataRoot.Name() }

// TelegramInboundRef encodes a shared file reference without overlapping any
// legacy scoped file path. The adapter supplies the file it just staged.
func (s *ChannelSession) TelegramInboundRef(filename string) (string, error) {
	if s.History.identity.Channel != "telegram" {
		return "", ErrNotFound
	}
	ref, err := filepath.Rel(s.DataDirectory(), filename)
	if err != nil {
		return "", err
	}
	ref = filepath.ToSlash(ref)
	if !validSharedInboundRef(ref) {
		return "", errors.New("invalid Telegram inbound file reference")
	}
	return sharedFilePrefix + ref, nil
}

const sharedFilePrefix = "data:"

func validSharedInboundRef(ref string) bool {
	return fs.ValidPath(ref) && sharedInboundRef.MatchString(ref) && !strings.ContainsAny(ref, ":\\\x00")
}

// ClaimInbound reserves a path until publication and registration finish.
func (s *ChannelSession) ClaimInbound(ctx context.Context, ref string) (func(), error) {
	if err := s.History.check(ctx, s.Key); err != nil {
		return nil, err
	}
	if !validSharedInboundRef(ref) {
		return nil, errors.New("invalid shared inbound file reference")
	}
	store := s.History.store
	if _, busy := store.inboundClaims.LoadOrStore(ref, struct{}{}); busy {
		return nil, fs.ErrExist
	}
	release := func() { store.inboundClaims.Delete(ref) }
	if err := checkSharedInboundRef(ctx, store.queries, ref); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (s *ChannelSession) attachmentLocation(ref string) (*os.Root, string, error) {
	if shared, ok := strings.CutPrefix(ref, sharedFilePrefix); ok {
		if s.History.identity.Channel != "telegram" || !validSharedInboundRef(shared) {
			return nil, "", ErrNotFound
		}
		return s.dataRoot, shared, nil
	}
	if s.legacy == nil {
		return nil, "", ErrNotFound
	}
	return s.legacy, ref, nil
}

// TelegramAttachmentPath resolves a registered attachment in this conversation.
func (s *ChannelSession) TelegramAttachmentPath(ctx context.Context, message string, part int) (string, error) {
	if s.History.identity.Channel != "telegram" {
		return "", ErrNotFound
	}
	if err := s.History.check(ctx, s.Key); err != nil {
		return "", err
	}
	ref, err := s.History.store.attachmentRef(ctx, s.History.scope, message, part)
	if err != nil {
		return "", err
	}
	root, path, err := s.attachmentLocation(ref)
	if err != nil {
		return "", err
	}
	file, err := openInboundFile(root, path)
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return filepath.Join(root.Name(), filepath.FromSlash(path)), nil
}

func (s *ChannelSession) SaveMedia(ctx context.Context, group *string, parts []MediaPart) error {
	if err := s.History.check(ctx, s.Key); err != nil {
		return err
	}
	if len(parts) == 0 || len(parts) > 10 {
		return errors.New("invalid media bundle size")
	}
	for _, part := range parts {
		if part.FileRef == nil {
			continue
		}
		root, ref, err := s.attachmentLocation(*part.FileRef)
		if err != nil {
			return err
		}
		if err := syncMediaFile(root, ref, strings.HasPrefix(*part.FileRef, sharedFilePrefix)); err != nil {
			return err
		}
	}
	return s.History.store.saveMediaParts(ctx, s.History.scope, group, parts, group != nil && s.History.identity.Channel == "telegram")
}

func (s *ChannelSession) MediaBundle(ctx context.Context, message, group string) (string, []MediaPart, error) {
	if err := s.History.check(ctx, s.Key); err != nil {
		return "", nil, err
	}
	return s.History.store.mediaBundle(ctx, s.History.scope, message, group)
}

func (s *ChannelSession) Authorize(ctx context.Context, identity Identity, key conversation.Key) error {
	if identity != s.History.identity {
		return ErrNotFound
	}
	return s.History.check(ctx, key)
}

// HasImages reports whether this authorized conversation has a catalogued image.
func (s *ChannelSession) HasImages(ctx context.Context) (bool, error) {
	if err := s.History.check(ctx, s.Key); err != nil {
		return false, err
	}
	present, err := s.History.store.queries.HasConversationImages(ctx, s.History.scope.id)
	return present != 0, err
}

func (s *ChannelSession) CheckAttachment(ctx context.Context, message string, part int) error {
	if s.History.identity.Channel == "feishu" {
		if err := s.History.check(ctx, s.Key); err != nil {
			return err
		}
		return s.checkFeishuFile(ctx, message, part)
	}
	_, err := s.TelegramAttachmentPath(ctx, message, part)
	return err
}
