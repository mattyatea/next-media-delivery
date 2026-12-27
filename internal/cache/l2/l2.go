// Package l2 defines the shared cache and its filesystem and no-op implementations.
package l2

import (
	"context"
	"time"
)

// Object is a retrieved L2 cache item.
type Object struct {
	Body        []byte
	ContentType string
	StoredAt    time.Time
}

// Store is the L2 cache abstraction.
type Store interface {
	// Get returns the object for the given key, or (nil, nil) on miss.
	Get(ctx context.Context, key string) (*Object, error)
	// Put treats body as read-only. It may be shared with the HTTP response and L1.
	Put(ctx context.Context, key string, body []byte, contentType string) error
	Delete(ctx context.Context, key string) error
	// Enabled returns false for NoopStore.
	Enabled() bool
}

// NoopStore is used when S3_ENABLED=false. All operations are no-ops.
type NoopStore struct{}

func NewNoopStore() *NoopStore { return &NoopStore{} }

func (n *NoopStore) Get(_ context.Context, _ string) (*Object, error)          { return nil, nil }
func (n *NoopStore) Put(_ context.Context, _ string, _ []byte, _ string) error { return nil }
func (n *NoopStore) Delete(_ context.Context, _ string) error                  { return nil }
func (n *NoopStore) Enabled() bool                                             { return false }
