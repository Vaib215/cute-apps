// Package remote is the contract for where encrypted bundles ("packs") live.
// The real implementation is Telegram (internal/tg); Dir is a local stand-in for tests.
package remote

import (
	"context"
	"errors"
	"io"
)

// Ref identifies one stored blob (for Telegram: the channel message ID, as decimal).
type Ref string

// ErrNotFound is returned when a Ref no longer exists remotely.
var ErrNotFound = errors.New("remote: not found")

// Remote stores immutable blobs. Implementations must be goroutine-safe and must
// retry/back off on rate limits internally (callers only see permanent failures
// or ctx cancellation).
type Remote interface {
	// Put uploads size bytes from r as one blob named name (name is cosmetic).
	Put(ctx context.Context, name string, r io.Reader, size int64) (Ref, error)
	// Get returns exactly length bytes starting at off within the blob.
	Get(ctx context.Context, ref Ref, off, length int64) ([]byte, error)
	// Delete removes blobs; missing refs are not an error.
	Delete(ctx context.Context, refs []Ref) error
	// SetPinned marks ref as the current index snapshot (one pinned blob at a time).
	SetPinned(ctx context.Context, ref Ref) error
	// Pinned returns the current index snapshot ref, or ErrNotFound.
	Pinned(ctx context.Context) (Ref, error)
}
