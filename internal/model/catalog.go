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
	fresh    bool
}

func NewCatalog(manual []string, discover func(context.Context) ([]CatalogEntry, error)) *Catalog {
	return &Catalog{manual: slices.Clone(manual), discover: discover}
}

func (c *Catalog) List(ctx context.Context) (entries []CatalogEntry, cached bool, err error) {
	if c.discover != nil {
		entries, err = c.discover(ctx)
		c.mu.Lock()
		c.fresh = err == nil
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

// LatestEfforts consults the last directory response without fetching it. A
// failed refresh makes even cached metadata unsuitable for validation.
func (c *Catalog) LatestEfforts(id string) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.discover != nil && !c.fresh {
		return nil, false
	}
	// List keeps the last entry for each exact ID.
	for _, entry := range slices.Backward(c.last) {
		if entry.ID == id {
			return entry.Efforts, true
		}
	}
	return nil, true
}

func validCatalogID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
}
