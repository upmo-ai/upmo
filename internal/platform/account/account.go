// Package account tells a person's open tabs which of their lists changed.
// It carries no row, id or title: only the name of a list, which the page
// then reads through its own GET route. It knows nothing of tasks or notices;
// the caller hands it one named reader per list.
package account

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/upmo-ai/upmo/internal/platform/stream"
)

// Reader reads one list of a person with that person's own access. Its
// result is only hashed, never sent.
type Reader[A any] struct {
	List string
	Read func(ctx context.Context, access A) (any, error)
}

// Change says that a list changed. ID is the hub's cursor and never leaves
// the process; only List is sent.
type Change struct {
	ID   string
	List string
}

// Hub fans a person's changes out to their open streams. The key is the
// person's id.
type Hub[A any] = stream.Hub[A, Change, struct{}]

// NewHub returns a hub over readers that hears of changes from feed.
func NewHub[A any](readers []Reader[A], feed stream.Feed, log *slog.Logger, cfg stream.Config) *Hub[A] {
	return stream.NewHub[A, Change, struct{}]("account", func(c Change) string { return c.ID }, newRows(readers), feed, log, cfg)
}

// rows keeps, per person and list, the hash of the last read and the id of
// the last change. Ids are fixed-width and rise within the process, so they
// are the hub's cursor: a stream that opens with an empty one gets all three.
// shortcut: it drops nothing, about 200 bytes per person who ever connected;
// forget a person with no stream if that ever counts.
type rows[A any] struct {
	readers []Reader[A]

	mu   sync.Mutex
	last uint64
	seen map[string]map[string]mark
}

type mark struct {
	hash [sha256.Size]byte
	id   string
}

func newRows[A any](readers []Reader[A]) *rows[A] {
	return &rows[A]{readers: readers, seen: map[string]map[string]mark{}}
}

// Check lets every stream read: its key is the person the session names,
// and each read runs with that person's own access.
func (r *rows[A]) Check(context.Context, A, string) error { return nil }

// Tail reads every list of the person and answers those whose last change
// is after the cursor, oldest first. A failed read answers nothing; the next
// read tries again.
func (r *rows[A]) Tail(ctx context.Context, access A, person, after string, _ int) (stream.Tail[Change, struct{}], error) {
	hashes := make([][sha256.Size]byte, len(r.readers))
	for i, reader := range r.readers {
		list, err := reader.Read(ctx, access)
		if err != nil {
			return stream.Tail[Change, struct{}]{}, fmt.Errorf("account: read %s: %w", reader.List, err)
		}
		body, err := json.Marshal(list)
		if err != nil {
			return stream.Tail[Change, struct{}]{}, fmt.Errorf("account: hash %s: %w", reader.List, err)
		}
		hashes[i] = sha256.Sum256(body)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	marks := r.seen[person]
	if marks == nil {
		marks = map[string]mark{}
		r.seen[person] = marks
	}
	var tail stream.Tail[Change, struct{}]
	for i, reader := range r.readers {
		m, ok := marks[reader.List]
		if !ok || m.hash != hashes[i] {
			r.last++
			m = mark{hash: hashes[i], id: fmt.Sprintf("%020d", r.last)}
			marks[reader.List] = m
		}
		if m.id > after {
			tail.Events = append(tail.Events, Change{ID: m.id, List: reader.List})
		}
	}
	// The hub skips an id at or below the cursor it reached, so any other
	// order would lose a change.
	slices.SortFunc(tail.Events, func(a, b Change) int { return strings.Compare(a.ID, b.ID) })
	return tail, nil
}
