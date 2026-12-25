package brainops

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	knowledgegateway "github.com/upmo-ai/upmo/internal/knowledge/adapters/gateway"
	knowledgeapp "github.com/upmo-ai/upmo/internal/knowledge/app"
	knowledgedomain "github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

const (
	reindexBatchSize = 64
	reindexStalled   = 30 * time.Minute
	reindexSlice     = 40 * time.Second
)

var errEmbeddingReindexLock = errors.New("embedding reindex switch lock")

// EmbeddingReindexArgs is the periodic worker job that advances a running
// embedding reindex by one bounded batch.
type EmbeddingReindexArgs struct{}

func (EmbeddingReindexArgs) Kind() string { return "embedding_reindex" }

// EmbeddingReindexDeps are the worker-owned dependencies of the reindex job.
type EmbeddingReindexDeps struct {
	Owner            *pgxpool.Pool
	Embedder         interface{ Embed(context.Context, []string) (string, [][]float32, error) }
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
	ID         string
	AccountID  string
	Model      string
	ProgressAt time.Time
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
			return EmbeddingReindexArgs{}, &river.InsertOpts{UniqueOpts: river.UniqueOpts{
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
	err := runEmbeddingReindex(ctx, w.deps)
	if errors.Is(err, errEmbeddingReindexLock) {
		return river.JobSnooze(time.Second)
	}
	return err
}

// RunEmbeddingReindex advances a running reindex once. Gateway failures other
// than a refused account are intentionally retried by the next periodic tick.
func RunEmbeddingReindex(ctx context.Context, deps EmbeddingReindexDeps) error {
	err := runEmbeddingReindex(ctx, deps)
	if errors.Is(err, errEmbeddingReindexLock) {
		return nil
	}
	return err
}

func runEmbeddingReindex(ctx context.Context, deps EmbeddingReindexDeps) error {
	if deps.Owner == nil {
		return errors.New("brain: embedding reindex has no owner pool")
	}
	run, found, err := reindexRunning(ctx, deps.Owner)
	if err != nil || !found {
		return err
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	if deps.Embedder == nil {
		return failEmbeddingReindex(ctx, deps, run.ID, "The worker needs UPMO_GATEWAY_URL and UPMO_GATEWAY_KEY.")
	}
	if now.Sub(run.ProgressAt) > reindexStalled {
		return failEmbeddingReindex(ctx, deps, run.ID, "No text could be embedded for 30 minutes.")
	}
	items, err := reindexBatch(ctx, deps.Owner)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return switchEmbeddingReindex(ctx, deps, run, now)
	}
	texts := make([]string, len(items))
	for i, item := range items {
		texts[i] = knowledgeapp.EmbedText(item.Prefix, item.Body)
	}
	slice, cancel := context.WithTimeout(ctx, reindexSlice)
	defer cancel()
	model, vectors, err := deps.Embedder.Embed(slice, texts)
	var gatewayErr knowledgegateway.HTTPError
	if errors.As(err, &gatewayErr) && gatewayErr.Status == 403 {
		return failEmbeddingReindex(ctx, deps, run.ID, "The new embedding account can no longer be used.")
	}
	if err != nil || model != run.Model || len(vectors) != len(items) {
		return nil
	}
	for _, vector := range vectors {
		if knowledgedomain.VectorOK(vector) != nil {
			return nil
		}
	}
	if err := storeReindexBatch(ctx, deps.Owner, run.ID, items, vectors, now); err != nil {
		return err
	}
	return switchEmbeddingReindex(ctx, deps, run, now)
}

func reindexRunning(ctx context.Context, owner *pgxpool.Pool) (reindexRun, bool, error) {
	var run reindexRun
	err := owner.QueryRow(ctx, `
		SELECT run_id::text, account_id::text, model, progress_at
		FROM gateway.embedding_reindex WHERE id AND state = 'running'`).Scan(
		&run.ID, &run.AccountID, &run.Model, &run.ProgressAt)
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
		SELECT fact.id::text, fact.claim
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

func storeReindexBatch(ctx context.Context, owner *pgxpool.Pool, runID string, items []reindexItem, vectors [][]float32, now time.Time) error {
	tx, err := owner.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var held bool
	err = tx.QueryRow(ctx, `
		SELECT true FROM gateway.embedding_reindex
		WHERE id AND run_id = $1::uuid AND state = 'running' FOR SHARE`, runID).Scan(&held)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	encoded := make([]string, len(vectors))
	for i, vector := range vectors {
		encoded[i] = reindexVector(vector)
	}
	if items[0].FactID == "" {
		sources := make([]string, len(items))
		revisions := make([]int, len(items))
		seqs := make([]int, len(items))
		for i, item := range items {
			sources[i], revisions[i], seqs[i] = item.SourceID, item.Revision, item.Seq
		}
		_, err = tx.Exec(ctx, `
			WITH input AS (
				SELECT * FROM unnest($1::uuid[], $2::int[], $3::int[], $4::text[])
				  AS x(source_id, revision, seq, embedding)
			)
			INSERT INTO knowledge.chunk_vectors_next (source_id, revision, seq, embedding)
			SELECT input.source_id, input.revision, input.seq, input.embedding::halfvec(1024)
			FROM input JOIN knowledge.chunks AS chunk
			  ON (chunk.source_id, chunk.revision, chunk.seq) = (input.source_id, input.revision, input.seq)
			ON CONFLICT DO NOTHING`, sources, revisions, seqs, encoded)
	} else {
		facts := make([]string, len(items))
		for i, item := range items {
			facts[i] = item.FactID
		}
		_, err = tx.Exec(ctx, `
			WITH input AS (
				SELECT * FROM unnest($1::uuid[], $2::text[]) AS x(fact_id, embedding)
			)
			INSERT INTO memory.fact_vectors_next (fact_id, embedding)
			SELECT input.fact_id, input.embedding::halfvec(1024)
			FROM input JOIN memory.facts AS fact ON fact.id = input.fact_id
			ON CONFLICT DO NOTHING`, facts, encoded)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE gateway.embedding_reindex
		SET done = (SELECT count(*) FROM knowledge.chunk_vectors_next) + (SELECT count(*) FROM memory.fact_vectors_next),
		    total = (SELECT count(*) FROM knowledge.chunks) + (SELECT count(*) FROM memory.facts),
		    progress_at = $2
		WHERE id AND run_id = $1::uuid AND state = 'running'`, runID, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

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
		                          WHERE (next.source_id, next.revision, next.seq) = (chunk.source_id, chunk.revision, chunk.seq)))
		     + (SELECT count(*) FROM memory.facts AS fact
		        WHERE NOT EXISTS (SELECT 1 FROM memory.fact_vectors_next AS next WHERE next.fact_id = fact.id))`).Scan(&missing); err != nil {
		return err
	}
	if missing != 0 {
		return nil
	}
	var oldAccount, oldModel string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(embed_account_id::text, ''), embed_model FROM identity.workspace WHERE id`).Scan(&oldAccount, &oldModel); err != nil {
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
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge.chunk_vectors_next`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM memory.fact_vectors_next`); err != nil {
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
