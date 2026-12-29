package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ErrDisabled is returned by the disabled store when a blob operation is
// attempted: an external attachment row exists, but no blob store is
// configured to serve it.
var ErrDisabled = errors.New("attachment blob store is not configured")

// disabledStore is the Store selected when no blob-store location is
// configured. Every attachment stays inline in the database; the store is
// never asked to write, but a row left over from an earlier external-store
// configuration still points at it, so reads and deletes fail loudly
// instead of silently returning a partial payload.
type disabledStore struct{}

// NewDisabledStore returns the store used when no blob-store location is
// configured, instrumented with m so its counters stay registered exactly as
// they are for a configured backend; operations fail with ErrDisabled
// instead of writing anywhere.
func NewDisabledStore(m *Metrics) Store {
	return newInstrumentedStore(disabledStore{}, m)
}

// Enabled reports whether store is a configured blob store rather than the
// disabled stand-in. It is the signal the inbox uses to keep every payload
// inline: with external storage unconfigured, no row is ever split out.
func Enabled(store Store) bool {
	if _, ok := store.(*instrumentedStore); !ok {
		return store != nil
	}
	_, disabled := store.(*instrumentedStore).inner.(disabledStore)
	return !disabled
}

// Put stores data under key.
func (disabledStore) Put(_ context.Context, _ string, _ []byte) error {
	return ErrDisabled
}

// Open returns a reader over the blob at key.
func (disabledStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("%w: no blob store to open %q from", ErrDisabled, key)
}

// Delete removes the blob at key.
func (disabledStore) Delete(_ context.Context, _ string) error {
	return ErrDisabled
}

// Stat returns the size of the blob at key.
func (disabledStore) Stat(_ context.Context, _ string) (Stat, error) {
	return Stat{}, ErrDisabled
}

// List streams every blob. With no store configured there is nothing to
// walk, so an empty listing is the honest answer: every key is unreferenced
// only in the delete direction, and the sweep never deletes through a
// disabled store because it deletes nothing it cannot list.
func (disabledStore) List(_ context.Context, _ func(ObjectInfo) error) error {
	return nil
}
