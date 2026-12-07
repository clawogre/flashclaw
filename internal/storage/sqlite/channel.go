package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/vision"
)

// Channels binds the service's serial channel workers to a shared database and
// media roots. The caller keeps the database and roots open until workers stop.
type Channels struct {
	store *Store
	roots MediaRoots

	mu              sync.Mutex
	recovered       map[Scope]bool
	connections     map[string]connectionGrant
	connectionReady chan struct{}
	memoryPlatforms int
	excludeMemory   bool
}

func NewChannels(store *Store, roots MediaRoots) *Channels {
	return &Channels{store: store, roots: roots, recovered: make(map[Scope]bool)}
}

type ChannelSession struct {
	History   *TextHistory
	Key       conversation.Key
	Session   *conversation.Session
	Images    vision.Storage
	Media     *os.Root
	mediaRoot *os.Root
	dataRoot  *os.Root
}

// Bind must run in the worker that serializes turns for this native identity.
func (c *Channels) Bind(ctx context.Context, identity Identity, displayName *string, key conversation.Key, model conversation.Model, authorize Authorize, memoryExcluded bool) (*ChannelSession, error) {
	if c == nil || c.store == nil || c.roots.Attachments == nil || c.roots.Images == nil {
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
	if c == nil || c.store == nil || c.roots.Attachments == nil || c.roots.Images == nil {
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
		Images: channelImages{history: history, storage: images}, Media: root, mediaRoot: c.roots.Attachments, dataRoot: c.roots.Images,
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

func (s *ChannelSession) SaveMedia(ctx context.Context, group *string, parts []MediaPart) error {
	if err := s.History.check(ctx, s.Key); err != nil {
		return err
	}
	return s.History.store.SaveMedia(ctx, s.History.scope, s.mediaRoot, group, parts)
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
	if err := s.History.check(ctx, s.Key); err != nil {
		return err
	}
	if s.History.identity.Channel == "feishu" {
		return s.checkFeishuFile(ctx, message, part)
	}
	file, err := s.History.store.OpenAttachment(ctx, s.History.scope, s.mediaRoot, message, part)
	if err != nil {
		return err
	}
	return file.Close()
}
