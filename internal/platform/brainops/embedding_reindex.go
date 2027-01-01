package brainops

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

const (
	reindexBatchSize = 64
	reindexStalled   = 30 * time.Minute
	reindexSlice     = 40 * time.Second
)

var (
	errEmbeddingReindexLock    = errors.New("embedding reindex switch lock")
	errEmbeddingReindexAccount = errors.New("embedding reindex account refused")
)

const reindexAccountRefused = "The new embedding account can no longer be used."

// EmbeddingReindexArgs is the periodic worker job that advances a running
// embedding reindex by one bounded slice.
type EmbeddingReindexArgs struct{}

func (EmbeddingReindexArgs) Kind() string { return "embedding_reindex" }

// EmbeddingReindexDeps are the worker-owned dependencies of the reindex job.
type EmbeddingReindexDeps struct {
	Owner    *pgxpool.Pool
	Embedder interface {
		Embed(context.Context, []string) (string, [][]float32, error)
	}
	SettingsManagers func(context.Context) ([]string, error)
	Notify           func(context.Context, pgx.Tx, string, string) error
	Now              func() time.Time
	Log              *slog.Logger
}

type embeddingReindexWorker struct {
	river.WorkerDefaults[EmbeddingReindexArgs]
	deps EmbeddingReindexDeps
}

type reindexRun struct {
	ID        string
	AccountID string
	Model     string
}

type reindexItem struct {
	SourceID string
	Revision int
	Seq      int
	FactID   string
	Prefix   string
	Body     string
}

// AddEmbeddingReindex registers the periodic reindex worker.
func AddEmbeddingReindex(workers *river.Workers, deps EmbeddingReindexDeps) {
	river.AddWorker(workers, &embeddingReindexWorker{deps: deps})
}

// EmbeddingReindexPeriodic runs at startup and every ten seconds. State-based
// uniqueness leaves only one pending or active slice across worker processes.
func EmbeddingReindexPeriodic() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(10*time.Second),
		func() (river.JobArgs, *river.InsertOpts) {
			return EmbeddingReindexArgs{}, &river.InsertOpts{MaxAttempts: 1, UniqueOpts: river.UniqueOpts{
				ByState: []rivertype.JobState{
					rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
					rivertype.JobStateRetryable, rivertype.JobStateScheduled,
				},
			}}
		},
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}

func (w *embeddingReindexWorker) Timeout(*river.Job[EmbeddingReindexArgs]) time.Duration {
	return 10 * time.Minute
}

func (w *embeddingReindexWorker) Work(ctx context.Context, _ *river.Job[EmbeddingReindexArgs]) error {
	return RunEmbeddingReindex(ctx, w.deps)
}

// RunEmbeddingReindex embeds batch after batch for one slice, and switches
// when no row is left. The slice limits when a batch or a switch may start,
// never a switch that has started. A failure is tried again on the next tick.
func RunEmbeddingReindex(ctx context.Context, deps EmbeddingReindexDeps) error {
	run, found, err := reindexRunning(ctx, deps.Owner)
	if err != nil || !found {
		return err
	}
	if deps.Embedder == nil {
		return failEmbeddingReindex(ctx, deps, run.ID, "The worker needs UPMO_GATEWAY_URL and UPMO_GATEWAY_KEY.")
	}
	for started := time.Now(); time.Since(started) < reindexSlice; {
		current, found, err := reindexRunning(ctx, deps.Owner)
		if err != nil || !found || current.ID != run.ID {
			return err
		}
		items, err := reindexBatch(ctx, deps.Owner)
		if err != nil {
			return err
		}
		if len(items) > 0 {
			stored, err := embedReindexBatch(ctx, deps, current, items)
			if err != nil || !stored {
				return err
			}
			continue
		}
		err = switchEmbeddingReindex(ctx, deps, current, reindexNow(deps))
		switch {
		case err == nil:
		case errors.Is(err, errEmbeddingReindexAccount):
			return failEmbeddingReindex(ctx, deps, run.ID, reindexAccountRefused)
		case errors.Is(err, errEmbeddingReindexLock):
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			// A next try would block writers just as long and end the same way.
			late, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			return failEmbeddingReindex(late, deps, run.ID, "The switch to the new model took too long.")
		default:
			return err
		}
	}
	return nil
}

// embedReindexBatch embeds and stages one batch. It reports false when any row
// of it is not staged, which ends the slice.
func embedReindexBatch(ctx context.Context, deps EmbeddingReindexDeps, run reindexRun, items []reindexItem) (bool, error) {
	texts := make([]string, len(items))
	for i, item := range items {
		texts[i] = knowledge.EmbedText(item.Prefix, item.Body)
	}
	call, cancel := context.WithTimeout(ctx, reindexSlice)
	defer cancel()
	model, vectors, err := deps.Embedder.Embed(call, texts)
	var gatewayErr knowledge.EmbedError
	if errors.As(err, &gatewayErr) && gatewayErr.Status == http.StatusForbidden {
		return false, failEmbeddingReindex(ctx, deps, run.ID, reindexAccountRefused)
	}
	usable := err == nil && model == run.Model && len(vectors) == len(items) &&
		!slices.ContainsFunc(vectors, func(v []float32) bool { return knowledge.VectorOK(v) != nil })
	now := reindexNow(deps)
	if !usable {
		logReindexBatchFailure(deps.Log, run.ID, gatewayErr.Status)
		var since time.Time
		err := deps.Owner.QueryRow(ctx, `
			UPDATE gateway.embedding_reindex SET failing_since = COALESCE(failing_since, $2)
			WHERE id AND run_id = $1::uuid AND state = 'running'
			RETURNING failing_since`, run.ID, now).Scan(&since)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if now.Sub(since) > reindexStalled {
			return false, failEmbeddingReindex(ctx, deps, run.ID, "No text could be embedded for 30 minutes.")
		}
		return false, nil
	}
	return storeReindexBatch(ctx, deps.Owner, run.ID, items, vectors, now)
}

func reindexNow(deps EmbeddingReindexDeps) time.Time {
	if deps.Now != nil {
		return deps.Now()
	}
	return time.Now()
}

func logReindexBatchFailure(log *slog.Logger, runID string, status int) {
	if log == nil {
		return
	}
	if status != 0 {
		log.Warn("embedding reindex batch failed", "run_id", runID, "status", status)
		return
	}
	log.Warn("embedding reindex batch failed", "run_id", runID)
}

func reindexRunning(ctx context.Context, owner *pgxpool.Pool) (reindexRun, bool, error) {
	var run reindexRun
	err := owner.QueryRow(ctx, `
		SELECT run_id::text, account_id::text, model
		FROM gateway.embedding_reindex WHERE id AND state = 'running'`).Scan(
		&run.ID, &run.AccountID, &run.Model)
	if errors.Is(err, pgx.ErrNoRows) {
		return reindexRun{}, false, nil
	}
	return run, err == nil, err
}

func reindexBatch(ctx context.Context, owner *pgxpool.Pool) ([]reindexItem, error) {
	rows, err := owner.Query(ctx, `
		SELECT chunk.source_id::text, chunk.revision, chunk.seq, chunk.context_prefix, chunk.body
		FROM knowledge.chunks AS chunk
		LEFT JOIN knowledge.chunk_vectors_next AS next
		  ON (next.source_id, next.revision, next.seq) = (chunk.source_id, chunk.revision, chunk.seq)
		 -- A vector made with an older prefix counts as not staged.
		 AND next.context_prefix = chunk.context_prefix
		WHERE next.source_id IS NULL
		ORDER BY chunk.source_id, chunk.revision, chunk.seq
		LIMIT $1`, reindexBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []reindexItem
	for rows.Next() {
		var item reindexItem
		if err := rows.Scan(&item.SourceID, &item.Revision, &item.Seq, &item.Prefix, &item.Body); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil || len(items) != 0 {
		return items, err
	}
	rows.Close()
	rows, err = owner.Query(ctx, `
		-- A typed fact has no length limit. One the provider refuses would end
		-- every run, so the job sends at most what memory keeps of a message.
		SELECT fact.id::text, left(fact.claim, 4000)
		FROM memory.facts AS fact
		LEFT JOIN memory.fact_vectors_next AS next ON next.fact_id = fact.id
		WHERE next.fact_id IS NULL
		ORDER BY fact.id
		LIMIT $1`, reindexBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item reindexItem
		if err := rows.Scan(&item.FactID, &item.Body); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// storeReindexBatch stages the batch for its run and reports whether every row
// was staged. A row that a deletion holds is skipped: waiting for it could
// deadlock with the person who deletes.
func storeReindexBatch(ctx context.Context, owner *pgxpool.Pool, runID string, items []reindexItem, vectors [][]float32, now time.Time) (bool, error) {
	tx, err := owner.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var held bool
	err = tx.QueryRow(ctx, `
		SELECT true FROM gateway.embedding_reindex
		WHERE id AND run_id = $1::uuid AND state = 'running' FOR UPDATE`, runID).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var tag pgconn.CommandTag
	encoded := make([]string, len(vectors))
	for i, vector := range vectors {
		encoded[i] = reindexVector(vector)
	}
	if items[0].FactID == "" {
		sources := make([]string, len(items))
		revisions := make([]int, len(items))
		seqs := make([]int, len(items))
		prefixes := make([]string, len(items))
		bodies := make([]string, len(items))
		for i, item := range items {
			sources[i], revisions[i], seqs[i] = item.SourceID, item.Revision, item.Seq
			prefixes[i], bodies[i] = item.Prefix, item.Body
		}
		tag, err = tx.Exec(ctx, `
			WITH input AS (
				SELECT * FROM unnest($1::uuid[], $2::int[], $3::int[], $4::text[], $5::text[], $6::text[])
				  AS x(source_id, revision, seq, prefix, body, embedding)
			)
			INSERT INTO knowledge.chunk_vectors_next (source_id, revision, seq, embedding, context_prefix)
			SELECT input.source_id, input.revision, input.seq, input.embedding::halfvec(1024), input.prefix
			FROM input JOIN knowledge.chunks AS chunk
			  ON (chunk.source_id, chunk.revision, chunk.seq) = (input.source_id, input.revision, input.seq)
			 -- A source deleted and added again under its id reuses the key.
			 AND (chunk.context_prefix, chunk.body) = (input.prefix, input.body)
			FOR KEY SHARE OF chunk SKIP LOCKED
			ON CONFLICT (source_id, revision, seq) DO UPDATE
			SET embedding = EXCLUDED.embedding, context_prefix = EXCLUDED.context_prefix`, sources, revisions, seqs, prefixes, bodies, encoded)
	} else {
		facts := make([]string, len(items))
		for i, item := range items {
			facts[i] = item.FactID
		}
		tag, err = tx.Exec(ctx, `
			WITH input AS (
				SELECT * FROM unnest($1::uuid[], $2::text[]) AS x(fact_id, embedding)
			)
			INSERT INTO memory.fact_vectors_next (fact_id, embedding)
			SELECT input.fact_id, input.embedding::halfvec(1024)
			FROM input JOIN memory.facts AS fact ON fact.id = input.fact_id
			FOR KEY SHARE OF fact SKIP LOCKED
			ON CONFLICT DO NOTHING`, facts, encoded)
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `
		UPDATE gateway.embedding_reindex
		SET done = (SELECT count(*) FROM knowledge.chunk_vectors_next AS next
		            JOIN knowledge.chunks AS chunk
		              ON (chunk.source_id, chunk.revision, chunk.seq) = (next.source_id, next.revision, next.seq)
		             AND chunk.context_prefix = next.context_prefix)
		         + (SELECT count(*) FROM memory.fact_vectors_next),
		    total = (SELECT count(*) FROM knowledge.chunks) + (SELECT count(*) FROM memory.facts),
		    progress_at = $2, failing_since = NULL
		WHERE id AND run_id = $1::uuid AND state = 'running'`, runID, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == int64(len(items)), tx.Commit(ctx)
}

// switchEmbeddingReindex moves the setting and every vector to the new model
// in one transaction. Rows without a staged vector of their current prefix end
// it without a change.
// shortcut: writers wait about 1 ms per row during the switch, and 10 minutes
// caps it near 500,000 rows; use a second vector column with its own index
// when an install gets there.
func switchEmbeddingReindex(ctx context.Context, deps EmbeddingReindexDeps, run reindexRun, now time.Time) error {
	tx, err := deps.Owner.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE knowledge.chunks, memory.facts IN SHARE ROW EXCLUSIVE MODE NOWAIT`); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return errEmbeddingReindexLock
		}
		return err
	}
	var held bool
	err = tx.QueryRow(ctx, `
		SELECT true FROM gateway.embedding_reindex
		WHERE id AND run_id = $1::uuid AND state = 'running' FOR UPDATE`, run.ID).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var missing int64
	if err := tx.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM knowledge.chunks AS chunk
		        WHERE NOT EXISTS (SELECT 1 FROM knowledge.chunk_vectors_next AS next
		                          WHERE (next.source_id, next.revision, next.seq) = (chunk.source_id, chunk.revision, chunk.seq)
		                            AND next.context_prefix = chunk.context_prefix))
		     + (SELECT count(*) FROM memory.facts AS fact
		        WHERE NOT EXISTS (SELECT 1 FROM memory.fact_vectors_next AS next WHERE next.fact_id = fact.id))`).Scan(&missing); err != nil {
		return err
	}
	if missing != 0 {
		return nil
	}
	var usable bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM gateway.provider_accounts AS a
			WHERE a.id = $1::uuid AND a.enabled AND (a.house OR a.visibility = 'everyone')
			  AND NOT EXISTS (SELECT 1 FROM gateway.provider_models AS pm
			                  WHERE pm.account_id = a.id AND pm.model = $2 AND pm.retired))`,
		run.AccountID, run.Model).Scan(&usable); err != nil {
		return err
	}
	if !usable {
		return errEmbeddingReindexAccount
	}
	var oldAccount, oldModel *string
	if err := tx.QueryRow(ctx, `SELECT embed_account_id::text, NULLIF(embed_model, '') FROM identity.workspace WHERE id`).Scan(&oldAccount, &oldModel); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE identity.workspace SET embed_account_id = $1::uuid, embed_model = $2 WHERE id`, run.AccountID, run.Model); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE knowledge.chunks AS chunk SET embedding = next.embedding, embedding_model = $1
		FROM knowledge.chunk_vectors_next AS next
		WHERE (next.source_id, next.revision, next.seq) = (chunk.source_id, chunk.revision, chunk.seq)`, run.Model); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE memory.facts AS fact SET embedding = next.embedding, embedding_model = $1
		FROM memory.fact_vectors_next AS next WHERE next.fact_id = fact.id`, run.Model); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge.chunk_vectors_next`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM memory.fact_vectors_next`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE gateway.embedding_reindex
		SET state = 'done',
		    done = (SELECT count(*) FROM knowledge.chunks) + (SELECT count(*) FROM memory.facts),
		    total = (SELECT count(*) FROM knowledge.chunks) + (SELECT count(*) FROM memory.facts),
		    finished_at = $2
		WHERE id AND run_id = $1::uuid AND state = 'running'`, run.ID, now); err != nil {
		return err
	}
	if err := audit.Record(audit.WithRunner(ctx, audit.CredentialService), tx, audit.Event{
		Action: audit.EmbeddingUpdate, Outcome: audit.Success, TargetID: "workspace",
		Changes: audit.Changes{Values: map[string]audit.Change{
			"account_id": {From: oldAccount, To: run.AccountID}, "model": {From: oldModel, To: run.Model},
		}},
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, table := range []string{"knowledge.chunks", "memory.facts"} {
		if _, err := deps.Owner.Exec(ctx, "VACUUM (ANALYZE) "+table); err != nil && deps.Log != nil {
			deps.Log.WarnContext(ctx, "embedding reindex vacuum failed", "table", table, "error", err)
		}
	}
	return nil
}

func failEmbeddingReindex(ctx context.Context, deps EmbeddingReindexDeps, runID, reason string) error {
	var managers []string
	var err error
	if deps.SettingsManagers != nil {
		managers, err = deps.SettingsManagers(ctx)
		if err != nil {
			return err
		}
	}
	tx, err := deps.Owner.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var changed bool
	err = tx.QueryRow(ctx, `
		UPDATE gateway.embedding_reindex
		SET state = 'failed', error = $2, finished_at = now()
		WHERE id AND run_id = $1::uuid AND state = 'running'
		RETURNING true`, runID, reason).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A row that an open deletion holds goes with it: waiting could deadlock.
	if _, err := tx.Exec(ctx, `
		DELETE FROM knowledge.chunk_vectors_next
		WHERE ctid = ANY(ARRAY(SELECT ctid FROM knowledge.chunk_vectors_next FOR UPDATE SKIP LOCKED))`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM memory.fact_vectors_next
		WHERE ctid = ANY(ARRAY(SELECT ctid FROM memory.fact_vectors_next FOR UPDATE SKIP LOCKED))`); err != nil {
		return err
	}
	for _, userID := range managers {
		if deps.Notify != nil {
			if err := deps.Notify(ctx, tx, userID, "Reindex failed. Search still uses the old model."); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func reindexVector(vector []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, value := range vector {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(value), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
