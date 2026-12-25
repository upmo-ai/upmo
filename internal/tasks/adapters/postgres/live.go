package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/tasks/app"
)

const (
	liveEvery   = 500 * time.Millisecond
	liveTimeout = 2 * time.Second
	liveMax     = 262144 // bytes, live_turns_body_check
)

// WriteLiveText stores text as the whole live text of the task's turn in
// flight, as upmo_runner. It answers app.ErrFenced when token is not the
// task's live claim. A private task makes the row private whatever private
// says.
func (s Store) WriteLiveText(ctx context.Context, access app.Access, taskID, token, text string, private bool) error {
	if _, err := uuid.Parse(token); err != nil {
		return app.ErrFenced
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The share lock waits for any writer that holds the task row, so the
	// live row's id is made after every event id that writer made and the
	// stream cursor never passes an event still to commit.
	var taskPrivate bool
	err = tx.QueryRow(ctx, `
		SELECT private_read FROM tasks.tasks
		WHERE id = $1::uuid AND claim_token = $2::uuid AND lease_until >= now()
		FOR SHARE`, taskID, token).Scan(&taskPrivate)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrFenced
	}
	if err != nil {
		return fmt.Errorf("tasks: lock live text: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks.live_turns (task_id, body, private_read)
		VALUES ($1::uuid, $2, $3)
		ON CONFLICT (task_id) DO UPDATE
		SET id = uuidv7(), body = EXCLUDED.body, private_read = EXCLUDED.private_read, updated_at = now()`,
		taskID, text, private || taskPrivate); err != nil {
		return fmt.Errorf("tasks: write live text: %w", err)
	}
	return tx.Commit(ctx)
}

// LiveText reads the live text of a task under the person's own row
// security. It reports false when there is no live row this person may see.
func (s Store) LiveText(ctx context.Context, access app.Access, taskID string) (string, bool, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var body string
	err = tx.QueryRow(ctx, `SELECT body FROM tasks.live_turns WHERE task_id = $1::uuid`, taskID).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: live text: %w", err)
	}
	return body, true, tx.Commit(ctx)
}

// liveWriter collects the text of one model call and writes the whole text
// so far at most every liveEvery, plus one timer write for a tail. It is best
// effort: the first failed write stops it for the call, and a write never
// takes longer than liveTimeout. close stops it and waits for a write in
// flight, so no write runs after the turn commits or the claim ends.
type liveWriter struct {
	ctx   context.Context
	write func(ctx context.Context, text string) error

	mu      sync.Mutex
	text    strings.Builder
	sent    int // length of text at the last write
	last    time.Time
	busy    bool
	timer   *time.Timer
	stopped bool
	wg      sync.WaitGroup
}

// add takes one delta. NUL bytes are dropped, and text past liveMax.
func (l *liveWriter) add(delta string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	delta = strings.ReplaceAll(delta, "\x00", "")
	if room := liveMax - l.text.Len(); len(delta) > room {
		for room > 0 && !utf8.RuneStart(delta[room]) {
			room--
		}
		delta = delta[:room]
	}
	l.text.WriteString(delta)
	l.schedule()
}

// schedule arms the next write unless one is in flight or armed or nothing
// is new. mu is held.
func (l *liveWriter) schedule() {
	if l.stopped || l.busy || l.timer != nil || l.text.Len() == l.sent {
		return
	}
	l.wg.Add(1)
	l.timer = time.AfterFunc(max(0, liveEvery-time.Since(l.last)), l.flush)
}

func (l *liveWriter) flush() {
	defer l.wg.Done()
	l.mu.Lock()
	l.timer = nil
	if l.stopped {
		l.mu.Unlock()
		return
	}
	text := l.text.String()
	l.busy, l.sent, l.last = true, len(text), time.Now()
	l.mu.Unlock()

	ctx, cancel := context.WithTimeout(l.ctx, liveTimeout)
	err := l.write(ctx, text)
	cancel()

	l.mu.Lock()
	defer l.mu.Unlock()
	l.busy = false
	if err != nil {
		l.stopped = true
		return
	}
	l.schedule()
}

func (l *liveWriter) close() {
	l.mu.Lock()
	l.stopped = true
	if l.timer != nil && l.timer.Stop() {
		l.timer = nil
		l.wg.Done()
	}
	l.mu.Unlock()
	l.wg.Wait()
}
