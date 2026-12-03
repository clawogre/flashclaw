package model

import (
	"context"
	"slices"
	"strings"
	"sync"
)

// CatalogEntry describes a model without coupling it to inference settings.
type CatalogEntry struct {
	ID    string
	Chat  ChatCapability
	Stale bool
}

type ChatCapability uint8

const (
	ChatUnknown ChatCapability = iota
	ChatSupported
	ChatUnsupported
)

type Catalog struct {
	manual   []string
	discover func(context.Context) ([]CatalogEntry, error)
	mu       sync.RWMutex
	last     []CatalogEntry
	cached   bool
}

func NewCatalog(manual []string, discover func(context.Context) ([]CatalogEntry, error)) *Catalog {
	return &Catalog{manual: slices.Clone(manual), discover: discover}
}

func (c *Catalog) List(ctx context.Context) (entries []CatalogEntry, cached bool, err error) {
	if c.discover != nil {
		entries, err = c.discover(ctx)
		c.mu.Lock()
		if err == nil {
			c.last, c.cached = slices.Clone(entries), true
		} else {
			entries, cached = c.last, c.cached
		}
		c.mu.Unlock()
	}
	merged := make(map[string]CatalogEntry)
	for _, id := range c.manual {
		if validCatalogID(id) {
			merged[id] = CatalogEntry{ID: id}
		}
	}
	for _, entry := range entries {
		if !validCatalogID(entry.ID) {
			continue
		}
		previous := merged[entry.ID]
		if previous.Chat > entry.Chat {
			entry.Chat = previous.Chat
		}
		entry.Stale = err != nil
		merged[entry.ID] = entry
	}
	entries = nil
	for _, entry := range merged {
		if entry.Chat != ChatUnsupported {
			entries = append(entries, entry)
		}
	}
	slices.SortFunc(entries, func(a, b CatalogEntry) int { return strings.Compare(a.ID, b.ID) })
	return
}

func (c *Catalog) KnownNonChat(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.ContainsFunc(c.last, func(entry CatalogEntry) bool {
		return entry.ID == name && entry.Chat == ChatUnsupported
	})
}

func validCatalogID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
}
