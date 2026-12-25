package account

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/metrics"
	"github.com/upmo-ai/upmo/internal/platform/stream"
)

// Handler serves GET /api/stream to a signed-in person: which of their lists
// changed, by name only.
type Handler[A any] struct {
	Hub *Hub[A]
	// Access names the person the session belongs to and their access.
	Access func(r *http.Request) (person string, access A, ok bool)
	// Renew resolves the access again on each refresh: false when the
	// session is gone.
	Renew   func(ctx context.Context, r *http.Request) (A, bool, error)
	Metrics *metrics.Registry
}

// Mount registers the stream route. guard runs first.
func (h Handler[A]) Mount(mux *http.ServeMux, guard func(http.Handler) http.Handler) {
	var next http.Handler = http.HandlerFunc(h.stream)
	if guard != nil {
		next = guard(next)
	}
	mux.Handle("GET /api/stream", next)
}

// changedJSON is the whole body of a changed event: a list name and nothing
// else.
type changedJSON struct {
	List string `json:"list"`
}

// stream names each of the person's lists on open, then each list that
// changes. The hub key is the session's own user id, never a request value.
// A quiet stream sends the beat event, since the browser shows no comment.
func (h Handler[A]) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	person, access, ok := h.Access(r)
	if !ok || person == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if h.Hub == nil {
		writeError(w, http.StatusInternalServerError, "stream")
		return
	}
	spec := stream.Spec[A]{Key: person, Person: person, Access: access}
	if h.Renew != nil {
		spec.Renew = func(ctx context.Context) (A, bool, error) { return h.Renew(ctx, r) }
	}
	sub, err := h.Hub.Subscribe(spec)
	switch {
	case errors.Is(err, stream.ErrPerson):
		writeError(w, http.StatusTooManyRequests, "too many open streams")
		return
	case errors.Is(err, stream.ErrFull):
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "too many open streams")
		return
	case err != nil:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "streams are not available")
		return
	}
	reason := "client left"
	defer func() { sub.Release(reason) }()
	h.Metrics.IncSSEStream("account")
	defer h.Metrics.DecSSEStream("account")

	header := w.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache, no-store")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	out := stream.NewSSEWriter(w)
	if out.Hello() != nil {
		reason = "write failed"
		return
	}

	beat := time.NewTicker(h.Hub.Heartbeat())
	defer beat.Stop()
	life := time.NewTimer(h.Hub.Lifetime())
	defer life.Stop()
	for {
		var err error
		select {
		case <-r.Context().Done():
			return
		case <-life.C:
			reason = "lifetime"
			return
		case <-beat.C:
			err = out.Event("beat", "", struct{}{})
		case <-sub.Closed():
			reason = sub.Reason()
			if reason == stream.EndAccess {
				_ = out.End(stream.EndAccess)
			}
			return
		case m := <-sub.Out():
			err = out.Event("changed", "", changedJSON{List: m.Event.List})
			sub.Taken()
		}
		if err != nil {
			reason = "write failed"
			return
		}
	}
}

func writeError(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": text})
}
