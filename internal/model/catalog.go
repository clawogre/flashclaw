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
	Stale bool
	// Nil means no capability metadata; a present empty list is authoritative.
	Efforts []string
}

type Catalog struct {
	manual   []string
	discover func(context.Context) ([]CatalogEntry, error)
	mu       sync.Mutex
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
		entry.Stale = err != nil
		merged[entry.ID] = entry
	}
	entries = nil
	for _, entry := range merged {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b CatalogEntry) int { return strings.Compare(a.ID, b.ID) })
	return
}

func validCatalogID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
}
