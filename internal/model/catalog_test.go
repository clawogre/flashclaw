package model

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCatalogMergesAndKeepsLastSuccessfulDiscovery(t *testing.T) {
	failure := false
	catalog := NewCatalog([]string{"a", "b", "hidden", "a"}, func(context.Context) ([]CatalogEntry, error) {
		if failure {
			return nil, errors.New("fixture discovery failed")
		}
		return []CatalogEntry{{ID: "a", Chat: ChatSupported}, {ID: "b"}, {ID: "c"}, {ID: "c"}, {ID: "hidden", Chat: ChatUnsupported}}, nil
	})
	entries, cached, err := catalog.List(t.Context())
	require.NoError(t, err)
	assert.False(t, cached)
	assert.Equal(t, []CatalogEntry{{ID: "a", Chat: ChatSupported}, {ID: "b"}, {ID: "c"}}, entries)
	assert.True(t, catalog.KnownNonChat("hidden"))

	failure = true
	entries, cached, err = catalog.List(t.Context())
	require.ErrorContains(t, err, "fixture discovery failed")
	assert.True(t, cached)
	assert.Equal(t, []CatalogEntry{{ID: "a", Chat: ChatSupported, Stale: true}, {ID: "b", Stale: true}, {ID: "c", Stale: true}}, entries)
}

func TestCatalogWithOnlyOneSourceOrNoModels(t *testing.T) {
	discover := func(context.Context) ([]CatalogEntry, error) { return []CatalogEntry{{ID: "found"}}, nil }
	fail := func(context.Context) ([]CatalogEntry, error) { return nil, errors.New("offline") }
	for _, tt := range []struct {
		name     string
		manual   []string
		discover func(context.Context) ([]CatalogEntry, error)
		want     []CatalogEntry
		fails    bool
	}{
		{name: "manual", manual: []string{"manual"}, want: []CatalogEntry{{ID: "manual"}}},
		{name: "discovery", discover: discover, want: []CatalogEntry{{ID: "found"}}},
		{name: "manual and discovery offline", manual: []string{"manual"}, discover: fail, want: []CatalogEntry{{ID: "manual"}}, fails: true},
		{name: "discovery offline", discover: fail, fails: true},
		{name: "empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			entries, cached, err := NewCatalog(tt.manual, tt.discover).List(t.Context())
			assert.Equal(t, tt.fails, err != nil)
			assert.False(t, cached)
			assert.Equal(t, tt.want, entries)
		})
	}
}
