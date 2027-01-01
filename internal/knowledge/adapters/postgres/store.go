package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks"
)

// Store is the knowledge tables. One method call is one transaction.
type Store struct {
	Pool     *pgxpool.Pool
	Enqueuer jobs.Enqueuer
	// ReplaceFolderGrants runs identity's owner-only share write inside a
	// transaction the store already opened, so folder.share seals in the
	// same commit. Nil refuses SaveShare.
	ReplaceFolderGrants func(ctx context.Context, tx pgx.Tx, folderID, visibility, teamID string, grants []domain.ShareGrant, grantedBy string) error
	// SharedRoute tells, inside a transaction the store already opened,
	// whether a chat route of that name is installed or shared with
	// everyone. Nil means no route.
	SharedRoute func(ctx context.Context, tx pgx.Tx, name string) (bool, error)
}

type rowTx struct {
	tx     pgx.Tx
	store  *Store
	access app.Access
}

func (s Store) InTx(ctx context.Context, access app.Access, fn func(app.Tx) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		err := s.inTxAttempt(ctx, access, fn)
		if attempt == 0 && oneEmbeddingModel(err) {
			continue
		}
		return denied(err)
	}
	return nil
}

func (s Store) inTxAttempt(ctx context.Context, access app.Access, fn func(app.Tx) error) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(rowTx{tx: tx, store: &s, access: access}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func oneEmbeddingModel(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == "one_embedding_model"
}

// denied turns a row security refusal (SQLSTATE 42501) into app.ErrAccess and
// returns any other error unchanged.
func denied(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		return app.ErrAccess
	}
	return err
}

func (s Store) CreateFolder(ctx context.Context, access app.Access, name string) (string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO knowledge.folders (owner_user_id, visibility, name)
		VALUES ($1::uuid, 'private', $2)
		RETURNING id::text`, access.UserID, name).Scan(&id)
	if err != nil {
		return "", denied(fmt.Errorf("knowledge: folder: %w", err))
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.FolderCreate,
		Outcome:  audit.Success,
		TargetID: id,
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// RenameFolder updates the folder name under edit policy. The name is
// content, so the event records the field name alone.
func (s Store) RenameFolder(ctx context.Context, access app.Access, folderID, name string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE knowledge.folders SET name = $2 WHERE id = $1::uuid`, folderID, name)
	if err != nil {
		return fmt.Errorf("knowledge: rename folder: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return app.ErrGone
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.FolderUpdate,
		Outcome:  audit.Success,
		TargetID: folderID,
		Changes:  audit.Changes{Fields: []string{"name"}},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DeleteFolder removes a folder. Sources and chunks CASCADE. Blob keys for
// original uploads are returned so the caller can remove volume files.
func (s Store) DeleteFolder(ctx context.Context, access app.Access, folderID string) ([]string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT blob_key FROM knowledge.sources
		WHERE folder_id = $1::uuid AND blob_key <> ''`, folderID)
	if err != nil {
		return nil, fmt.Errorf("knowledge: delete folder: %w", err)
	}
	keys := make([]string, 0)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, fmt.Errorf("knowledge: delete folder: %w", err)
		}
		keys = append(keys, key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge: delete folder: %w", err)
	}

	tag, err := tx.Exec(ctx, `DELETE FROM knowledge.folders WHERE id = $1::uuid`, folderID)
	if err != nil {
		return nil, fmt.Errorf("knowledge: delete folder: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, app.ErrGone
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.FolderDelete,
		Outcome:  audit.Success,
		TargetID: folderID,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return keys, nil
}

// CreatePending inserts a source waiting on fetch or conversion.
func (s Store) CreatePending(ctx context.Context, access app.Access, pending app.Pending) (string, string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var found string
	err = tx.QueryRow(ctx, `SELECT id::text FROM knowledge.folders WHERE id = $1::uuid`, pending.FolderID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", app.ErrGone
	}
	if err != nil {
		return "", "", fmt.Errorf("knowledge: pending: %w", err)
	}
	zero := make([]byte, 32)
	var id, version string
	err = tx.QueryRow(ctx, `
		INSERT INTO knowledge.sources (
			folder_id, title, body, sha256, revision, updated_at,
			kind, source_ref, provenance, status, error
		) VALUES (
			$1::uuid, $2, '', $3, 0, $4,
			$5, $6, $7, 'pending', ''
		)
		RETURNING id::text, xmin::text`,
		pending.FolderID, pending.Title, zero, time.Now().UTC(),
		pending.Kind, pending.SourceRef, pending.Provenance).Scan(&id, &version)
	if err != nil {
		return "", "", denied(fmt.Errorf("knowledge: pending: %w", err))
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.SourceAdd,
		Outcome:  audit.Success,
		TargetID: id,
		Changes: audit.Changes{
			Fields: []string{"kind", "revision"},
			Values: map[string]audit.Change{"kind": {To: pending.Kind}, "revision": {To: 0}},
		},
	}); err != nil {
		return "", "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", err
	}
	return id, version, nil
}

// SetBlobKey records the relative key for original upload bytes.
func (s Store) SetBlobKey(ctx context.Context, access app.Access, sourceID, version, blobKey string) (string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var next string
	err = tx.QueryRow(ctx, `
		UPDATE knowledge.sources
		SET blob_key = $2, updated_at = $3
		WHERE id = $1::uuid AND status = 'pending' AND xmin::text = $4
		RETURNING xmin::text`,
		sourceID, blobKey, time.Now().UTC(), version).Scan(&next)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("knowledge: blob key: %w", err)
	}
	return next, tx.Commit(ctx)
}

// MarkFailed records a failed fetch or conversion without publishing chunks.
func (s Store) MarkFailed(ctx context.Context, access app.Access, sourceID, version, message string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE knowledge.sources
		SET status = 'failed', error = $2, updated_at = $3
		WHERE id = $1::uuid AND status = 'pending' AND xmin::text = $4`,
		sourceID, message, time.Now().UTC(), version)
	if err != nil {
		return fmt.Errorf("knowledge: fail: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return app.ErrGone
	}
	return tx.Commit(ctx)
}

// ResetPending starts a new version even for a pending source so an older
// worker cannot finish the new run.
func (s Store) ResetPending(ctx context.Context, access app.Access, sourceID, version string) (string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var prior, current string
	err = tx.QueryRow(ctx, `
		SELECT status, xmin::text FROM knowledge.sources
		WHERE id = $1::uuid FOR NO KEY UPDATE`, sourceID).Scan(&prior, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("knowledge: reset: %w", err)
	}
	if current != version {
		return "", app.ErrReingest
	}
	var next string
	err = tx.QueryRow(ctx, `
		UPDATE knowledge.sources
		SET status = 'pending', error = '', updated_at = $2, enrich_run = NULL
		WHERE id = $1::uuid
		RETURNING xmin::text`,
		sourceID, time.Now().UTC()).Scan(&next)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("knowledge: reset: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.SourceReingest,
		Outcome:  audit.Success,
		TargetID: sourceID,
		Changes: audit.Changes{
			Fields: []string{"status"},
			Values: map[string]audit.Change{"status": {From: prior, To: "pending"}},
		},
	}); err != nil {
		return "", err
	}
	return next, tx.Commit(ctx)
}

// exactScanMax is the number of chunks in scope from which Near uses the
// vector index. Below it every chunk in scope is measured.
// shortcut: from this size the vector list is approximate and can hold fewer
// rows than the limit; full text still covers it. Raise it if recall suffers.
const exactScanMax = 20000

// visibleFolders returns the folders in scope that row security shows. The
// later queries filter on these ids, which an index can serve; row security
// still applies to every row they read.
func visibleFolders(ctx context.Context, tx pgx.Tx, folders []string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text FROM knowledge.folders WHERE $1::uuid[] IS NULL OR id = ANY ($1::uuid[])`, folders)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Lexical runs the full-text search over the folders in scope. Their languages
// come from their sources, one row per source; each language parses the query
// once and drives a per-language lateral that filters chunks on folder,
// language and body match. @@ is not leakproof, so under row security an index
// serves the folders and the words are tested per row. Each lateral keeps the
// rank order and limit, and the outer query applies them again across
// languages. The source join stays for the current revision and row security,
// and a prefix match alone still cannot introduce a hit.
func (s Store) Lexical(ctx context.Context, access app.Access, scope app.Scope, query string, limit int) ([]app.Hit, error) {
	hits, err := s.inScope(ctx, access, scope, func(tx pgx.Tx, folders []string) ([]app.Hit, error) {
		rows, err := tx.Query(ctx, `
			SELECT hits.source_id, hits.revision, hits.seq, hits.title, hits.folder_id, hits.folder_name,
			       hits.updated_at, hits.body, hits.provenance
			FROM (
				SELECT DISTINCT language FROM knowledge.sources WHERE folder_id = ANY ($1::uuid[])
			) AS lang
			CROSS JOIN LATERAL websearch_to_tsquery(lang.language, $2) AS q
			JOIN LATERAL (
				SELECT chunk.source_id::text AS source_id, chunk.revision, chunk.seq, source.title,
				       folder.id::text AS folder_id, folder.name AS folder_name, source.updated_at,
				       chunk.body, source.provenance,
				       ts_rank(chunk.body_tsv, q) + 0.3 * ts_rank(chunk.prefix_tsv, q) AS rank
				FROM knowledge.chunks AS chunk
				JOIN knowledge.sources AS source
				  ON source.id = chunk.source_id
				 AND source.revision = chunk.revision
				JOIN knowledge.folders AS folder ON folder.id = source.folder_id
				WHERE chunk.folder_id = ANY ($1::uuid[])
				  AND chunk.language = lang.language
				  AND chunk.body_tsv @@ q
				  AND ($3::timestamptz IS NULL OR source.updated_at >= $3)
				  AND ($4::timestamptz IS NULL OR source.updated_at <= $4)
				ORDER BY rank DESC, chunk.source_id::text, chunk.seq
				LIMIT $5
			) AS hits ON true
			ORDER BY hits.rank DESC, hits.source_id, hits.seq
			LIMIT $5`, folders, query, scope.From, scope.To, limit)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, scanHit)
	})
	if err != nil {
		return nil, fmt.Errorf("knowledge: search: %w", err)
	}
	return hits, nil
}

// embeddedFrom and embeddedWhere are the chunks Near may return: the current
// revision, in the folders, with a vector of the query's model, inside the dates.
const (
	embeddedFrom = `
		FROM knowledge.chunks AS chunk
		JOIN knowledge.sources AS source
		  ON source.id = chunk.source_id
		 AND source.revision = chunk.revision`
	embeddedWhere = `
		WHERE chunk.folder_id = ANY ($1::uuid[])
		  AND chunk.embedding IS NOT NULL
		  AND chunk.embedding_model = $2
		  AND ($3::timestamptz IS NULL OR source.updated_at >= $3)
		  AND ($4::timestamptz IS NULL OR source.updated_at <= $4)`
)

// The two forms of Near differ only in the inner order. The vector index can
// serve the bare distance and nothing else, so "+ 0" measures every chunk in
// scope. The outer sort is there because relaxed_order may return rows
// slightly out of order.
const (
	nearestHead = `
		WITH nearest AS MATERIALIZED (
		SELECT chunk.source_id::text AS source_id, chunk.revision, chunk.seq, source.title,
		       folder.id::text AS folder_id, folder.name AS folder_name, source.updated_at,
		       chunk.body, source.provenance, chunk.embedding <=> $5::halfvec(1024) AS distance` + embeddedFrom + `
		JOIN knowledge.folders AS folder ON folder.id = source.folder_id` + embeddedWhere + `
		ORDER BY `
	nearestTail = `
		LIMIT $6)
		SELECT source_id, revision, seq, title, folder_id, folder_name, updated_at, body, provenance
		FROM nearest ORDER BY distance + 0, source_id, seq`

	nearestExact   = nearestHead + `(chunk.embedding <=> $5::halfvec(1024)) + 0` + nearestTail
	nearestIndexed = nearestHead + `chunk.embedding <=> $5::halfvec(1024)` + nearestTail
)

// Near returns the closest embedded chunks in scope. Under exactScanMax chunks
// it measures them all: an index scan filters after it has walked the whole
// workspace, so a small folder beside a large one could find nothing.
func (s Store) Near(ctx context.Context, access app.Access, scope app.Scope, model string, vector []float32, limit int) ([]app.Hit, error) {
	hits, err := s.inScope(ctx, access, scope, func(tx pgx.Tx, folders []string) ([]app.Hit, error) {
		var chunks int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1`+embeddedFrom+embeddedWhere+` LIMIT $5) AS scoped`,
			folders, model, scope.From, scope.To, exactScanMax+1).Scan(&chunks); err != nil {
			return nil, err
		}
		if chunks == 0 {
			return nil, nil
		}
		nearest := nearestExact
		if chunks >= exactScanMax {
			nearest = nearestIndexed
			if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = relaxed_order`); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `SET LOCAL hnsw.ef_search = 100`); err != nil {
				return nil, err
			}
		}
		rows, err := tx.Query(ctx, nearest, folders, model, scope.From, scope.To, formatHalfvec(vector), limit)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, scanHit)
	})
	if err != nil {
		return nil, fmt.Errorf("knowledge: near: %w", err)
	}
	return hits, nil
}

// inScope runs find in one transaction with the folders in scope the person
// may view. No such folder is no hit, and a refused role is app.ErrAccess.
func (s Store) inScope(ctx context.Context, access app.Access, scope app.Scope, find func(tx pgx.Tx, folders []string) ([]app.Hit, error)) ([]app.Hit, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, denied(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	folders, err := visibleFolders(ctx, tx, scope.Folders)
	if err != nil {
		return nil, denied(err)
	}
	if len(folders) == 0 {
		return nil, nil
	}
	hits, err := find(tx, folders)
	if err != nil {
		return nil, denied(err)
	}
	return hits, tx.Commit(ctx)
}

func scanHit(row pgx.CollectableRow) (app.Hit, error) {
	var hit app.Hit
	var updated time.Time
	err := row.Scan(&hit.SourceID, &hit.Revision, &hit.Seq, &hit.Title, &hit.FolderID, &hit.FolderName,
		&updated, &hit.Body, &hit.Provenance)
	hit.UpdatedAt = updated.UTC().Format(time.RFC3339)
	return hit, err
}

func (s Store) begin(ctx context.Context, access app.Access) (pgx.Tx, error) {
	if s.Pool == nil {
		return nil, fmt.Errorf("knowledge: no database")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', $3, true),
		       set_config('upmo.shared_view', $4, true),
		       set_config('upmo.shared_edit', $5, true)`,
		accessArgs(access)...)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// accessArgs are the begin settings. An empty team or share list is "{}".
func accessArgs(access app.Access) []any {
	return []any{access.UserID, access.Allow, arrayOr(access.Teams), arrayOr(access.SharedView), arrayOr(access.SharedEdit)}
}

func arrayOr(literal string) string {
	if literal == "" {
		return "{}"
	}
	return literal
}

func (t rowTx) Current(ctx context.Context, folderID, sourceID string) (app.Current, error) {
	var folder, version string
	var revision int
	var hash []byte
	var mayEdit bool
	err := t.tx.QueryRow(ctx, `
		SELECT source.folder_id::text, source.revision, source.sha256, source.xmin::text,
		       identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
		FROM knowledge.sources AS source
		JOIN knowledge.folders AS folder ON folder.id = source.folder_id
		WHERE source.id = $1::uuid`, sourceID).Scan(&folder, &revision, &hash, &version, &mayEdit)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Current{}, nil
	}
	if err != nil {
		return app.Current{}, fmt.Errorf("knowledge: source: %w", err)
	}
	if folder != folderID {
		return app.Current{}, app.ErrFolder
	}
	// A viewer must not get an unchanged re-add answered as a skipped success.
	if !mayEdit {
		return app.Current{}, app.ErrAccess
	}
	if len(hash) != 32 {
		return app.Current{}, fmt.Errorf("knowledge: source hash")
	}
	current := app.Current{Found: true, ID: sourceID, Revision: revision, Version: version}
	copy(current.Hash[:], hash)
	return current, nil
}

// Resume restarts enrichment if needed on the row that Current read.
// A replacement can have the same ID, revision and hash.
func (t rowTx) Resume(ctx context.Context, folderID string, current app.Current) (string, error) {
	var prior string
	err := t.tx.QueryRow(ctx, `
		SELECT status FROM knowledge.sources
		WHERE id = $1::uuid AND folder_id = $2::uuid AND xmin::text = $3
		FOR NO KEY UPDATE`, current.ID, folderID, current.Version).Scan(&prior)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrReingest
	}
	if err != nil {
		return "", fmt.Errorf("knowledge: resume: %w", err)
	}
	if _, err := t.tx.Exec(ctx, `
		UPDATE knowledge.sources SET status = 'ready', error = '', enrich_run = NULL WHERE id = $1::uuid`, current.ID); err != nil {
		return "", fmt.Errorf("knowledge: resume: %w", err)
	}
	status, err := t.startEnrich(ctx, current.ID)
	if err != nil {
		return "", err
	}
	switch {
	case prior == "pending":
		// ResetPending already recorded the re-ingest.
	case prior == "ready" && status == "ready":
		audit.NoChange(ctx)
	default:
		if err := audit.Record(ctx, t.tx, audit.Event{
			Action:   audit.SourceReingest,
			Outcome:  audit.Success,
			TargetID: current.ID,
			Changes: audit.Changes{
				Fields: []string{"status"},
				Values: map[string]audit.Change{"status": {From: prior, To: status}},
			},
		}); err != nil {
			return "", err
		}
	}
	return status, nil
}

func (t rowTx) FindClip(ctx context.Context, sourceRef string) (string, string, error) {
	var id, folderID string
	err := t.tx.QueryRow(ctx, `
		SELECT id::text, folder_id::text
		FROM knowledge.sources
		WHERE kind = 'clip' AND source_ref = $1`, sourceRef).Scan(&id, &folderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("knowledge: clip: %w", err)
	}
	return id, folderID, nil
}

func (t rowTx) Save(
	ctx context.Context,
	draft app.Draft,
	hash [32]byte,
	pieces []app.Piece,
) (app.Result, error) {
	folderID, sourceID, title, body := draft.FolderID, draft.SourceID, draft.Title, draft.Body
	kind := draft.Kind
	if kind == "" {
		kind = "markdown"
	}
	provenance := draft.Provenance
	if provenance == "" {
		provenance = "curated"
	}
	ref := draft.SourceRef
	id := sourceID
	revision := 0
	// A source may publish with no pieces; its language then stays simple.
	lang := "pg_catalog.simple"
	if len(pieces) > 0 && pieces[0].Language != "" {
		lang = pieces[0].Language
	}
	if sourceID == "" {
		if draft.Reingest {
			return app.Result{}, app.ErrReingest
		}
		err := t.tx.QueryRow(ctx, `
			INSERT INTO knowledge.sources (
				folder_id, title, body, sha256, revision, updated_at,
				kind, source_ref, provenance, status, error, language
			) VALUES (
				$1::uuid, $2, $3, $4, 0, $5,
				$6, $7, $8, 'ready', '', $9::regconfig
			)
			RETURNING id::text`,
			folderID, title, body, hash[:], time.Now().UTC(),
			kind, ref, provenance, lang).Scan(&id)
		if err != nil {
			return app.Result{}, fmt.Errorf("knowledge: source: %w", err)
		}
	} else {
		tag, err := t.tx.Exec(ctx, `
			UPDATE knowledge.sources
			SET title = $3, body = $4, sha256 = $5, updated_at = $6,
			    status = 'ready', error = '', enrich_run = NULL, language = $9::regconfig,
			    source_ref = CASE WHEN $7 <> '' THEN $7 ELSE source_ref END,
			    provenance = CASE WHEN $8 <> '' THEN $8 ELSE provenance END
			WHERE id = $1::uuid AND folder_id = $2::uuid
			  AND (NOT $10::boolean OR xmin::text = $11)`,
			sourceID, folderID, title, body, hash[:], time.Now().UTC(), ref, provenance, lang, draft.Reingest, draft.Version)
		if err != nil {
			return app.Result{}, fmt.Errorf("knowledge: source: %w", err)
		}
		if tag.RowsAffected() == 0 {
			if draft.Reingest {
				return app.Result{}, app.ErrReingest
			}
			err = t.tx.QueryRow(ctx, `
				INSERT INTO knowledge.sources (
					id, folder_id, title, body, sha256, revision, updated_at,
					kind, source_ref, provenance, status, error, language
				) VALUES (
					$1::uuid, $2::uuid, $3, $4, $5, 0, $6,
					$7, $8, $9, 'ready', '', $10::regconfig
				)
				RETURNING id::text`,
				sourceID, folderID, title, body, hash[:], time.Now().UTC(),
				kind, ref, provenance, lang).Scan(&id)
			if err != nil {
				return app.Result{}, fmt.Errorf("knowledge: source: %w", err)
			}
		} else if err = t.tx.QueryRow(ctx, `
			SELECT revision, kind FROM knowledge.sources WHERE id = $1::uuid`, sourceID).Scan(&revision, &kind); err != nil {
			return app.Result{}, fmt.Errorf("knowledge: source: %w", err)
		}
	}
	newRev := revision + 1
	for i, piece := range pieces {
		vector := ""
		model := ""
		if piece.Vector != nil {
			vector = formatHalfvec(piece.Vector)
			model = piece.Model
		}
		pieceLang := piece.Language
		if pieceLang == "" {
			pieceLang = lang
		}
		if _, err := t.tx.Exec(ctx, `
			INSERT INTO knowledge.chunks (
				source_id, folder_id, revision, seq, body, context_prefix,
				embedding, embedding_model, heading_path, language
			) VALUES (
				$1::uuid, $10::uuid, $2, $3, $4, $5,
				NULLIF($6, '')::halfvec(1024), $7, $8, $9::regconfig
			)`, id, newRev, i, piece.Body, piece.Prefix, vector, model, piece.HeadingPath, pieceLang, folderID); err != nil {
			return app.Result{}, fmt.Errorf("knowledge: chunk: %w", err)
		}
	}
	if _, err := t.tx.Exec(ctx, `
		UPDATE knowledge.sources SET revision = $2 WHERE id = $1::uuid`, id, newRev); err != nil {
		return app.Result{}, fmt.Errorf("knowledge: revision: %w", err)
	}
	if _, err := t.tx.Exec(ctx, `
		DELETE FROM knowledge.chunks WHERE source_id = $1::uuid AND revision <> $2`, id, newRev); err != nil {
		return app.Result{}, fmt.Errorf("knowledge: revision: %w", err)
	}
	if err := audit.Record(ctx, t.tx, audit.Event{
		Action:   audit.SourceAdd,
		Outcome:  audit.Success,
		TargetID: id,
		Changes: audit.Changes{
			Fields: []string{"kind", "revision"},
			Values: map[string]audit.Change{"kind": {To: kind}, "revision": {To: newRev}},
		},
	}); err != nil {
		return app.Result{}, err
	}
	if t.store != nil && t.store.Enqueuer != nil && t.access.UserID != "" {
		if _, err := t.store.Enqueuer.InsertTx(ctx, t.tx, tasks.ScoutJobArgs{
			UserID:   t.access.UserID,
			Trigger:  "knowledge",
			SourceID: id,
		}, nil); err != nil {
			return app.Result{}, fmt.Errorf("knowledge: scout enqueue: %w", err)
		}
	}
	status, err := t.startEnrich(ctx, id)
	if err != nil {
		return app.Result{}, err
	}
	return app.Result{ID: id, Revision: newRev, Chunks: len(pieces), Status: status}, nil
}

// startEnrich gives the source a new run and its job when enrichment applies, and returns the status it left.
func (t rowTx) startEnrich(ctx context.Context, id string) (string, error) {
	if t.store == nil || t.store.Enqueuer == nil || t.store.SharedRoute == nil || t.access.UserID == "" {
		return "ready", nil
	}
	var left bool
	if err := t.tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM knowledge.chunks AS chunk
			JOIN knowledge.sources AS source ON source.id = chunk.source_id AND source.revision = chunk.revision
			WHERE source.id = $1::uuid AND chunk.seq < $2 AND chunk.context_prefix = '')`, id, app.EnrichCap).Scan(&left); err != nil {
		return "", fmt.Errorf("knowledge: start enrichment: %w", err)
	}
	if !left {
		return "ready", nil
	}
	shared, err := t.store.SharedRoute(ctx, t.tx, app.DistillRoute)
	if err != nil {
		return "", fmt.Errorf("knowledge: start enrichment: %w", err)
	}
	if !shared {
		return "ready", nil
	}
	run := uuid.NewString()
	if _, err := t.tx.Exec(ctx, `
		UPDATE knowledge.sources SET status = 'indexing', enrich_run = $2::uuid WHERE id = $1::uuid`, id, run); err != nil {
		return "", fmt.Errorf("knowledge: start enrichment: %w", err)
	}
	if _, err := t.store.Enqueuer.InsertTx(ctx, t.tx, app.EnrichJobArgs{
		UserID: t.access.UserID, SourceID: id, RunID: run,
	}, nil); err != nil {
		return "", fmt.Errorf("knowledge: enrichment enqueue: %w", err)
	}
	return "indexing", nil
}

func formatHalfvec(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// ListFolders returns folders this person can see under row security.
func (s Store) ListFolders(ctx context.Context, access app.Access) ([]app.Folder, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT folder.id::text, folder.name, count(source.id)::int,
		       COALESCE(GREATEST(uuid_extract_timestamp(folder.id), max(source.updated_at)), 'epoch'::timestamptz),
		       identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
		FROM knowledge.folders AS folder
		LEFT JOIN knowledge.sources AS source ON source.folder_id = folder.id
		GROUP BY folder.id
		ORDER BY folder.name`)
	if err != nil {
		return nil, fmt.Errorf("knowledge: list folders: %w", err)
	}
	defer rows.Close()

	out := make([]app.Folder, 0)
	for rows.Next() {
		var folder app.Folder
		var updated time.Time
		if err := rows.Scan(&folder.ID, &folder.Name, &folder.SourceCount, &updated, &folder.CanEdit); err != nil {
			return nil, fmt.Errorf("knowledge: list folders: %w", err)
		}
		folder.UpdatedAt = updated.UTC().Format(time.RFC3339)
		out = append(out, folder)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge: list folders: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ListSources returns sources in a folder this person can see. The body stays out.
func (s Store) ListSources(ctx context.Context, access app.Access, folderID string) ([]app.Source, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var found string
	err = tx.QueryRow(ctx, `SELECT id::text FROM knowledge.folders WHERE id = $1::uuid`, folderID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, app.ErrGone
	}
	if err != nil {
		return nil, fmt.Errorf("knowledge: list sources: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT id::text, title, kind, source_ref, provenance, status, error, revision, updated_at
		FROM knowledge.sources
		WHERE folder_id = $1::uuid
		ORDER BY updated_at DESC, id`, folderID)
	if err != nil {
		return nil, fmt.Errorf("knowledge: list sources: %w", err)
	}
	defer rows.Close()

	out := make([]app.Source, 0)
	for rows.Next() {
		var source app.Source
		var updated time.Time
		if err := rows.Scan(
			&source.ID, &source.Title, &source.Kind, &source.SourceRef, &source.Provenance,
			&source.Status, &source.Error, &source.Revision, &updated,
		); err != nil {
			return nil, fmt.Errorf("knowledge: list sources: %w", err)
		}
		source.UpdatedAt = updated.UTC().Format(time.RFC3339)
		out = append(out, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge: list sources: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ViewSource returns one source in a folder this person can see, including the body.
func (s Store) ViewSource(ctx context.Context, access app.Access, folderID, sourceID string) (app.SourceDetail, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.SourceDetail{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var found string
	err = tx.QueryRow(ctx, `SELECT id::text FROM knowledge.folders WHERE id = $1::uuid`, folderID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.SourceDetail{}, app.ErrGone
	}
	if err != nil {
		return app.SourceDetail{}, fmt.Errorf("knowledge: view source: %w", err)
	}

	var source app.SourceDetail
	var updated time.Time
	err = tx.QueryRow(ctx, `
		SELECT id::text, title, body, kind, source_ref, provenance, status, error, blob_key, revision, updated_at, xmin::text
		FROM knowledge.sources
		WHERE id = $1::uuid AND folder_id = $2::uuid`, sourceID, folderID).Scan(
		&source.ID, &source.Title, &source.Body, &source.Kind, &source.SourceRef,
		&source.Provenance, &source.Status, &source.Error, &source.BlobKey, &source.Revision, &updated, &source.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.SourceDetail{}, app.ErrGone
	}
	if err != nil {
		return app.SourceDetail{}, fmt.Errorf("knowledge: view source: %w", err)
	}
	source.UpdatedAt = updated.UTC().Format(time.RFC3339)
	if err := tx.Commit(ctx); err != nil {
		return app.SourceDetail{}, err
	}
	return source, nil
}

// DeleteSource removes a source in a folder the person can edit. Chunks and
// their embeddings go with it via ON DELETE CASCADE. The blob_key is returned
// so the caller can remove original upload bytes.
func (s Store) DeleteSource(ctx context.Context, access app.Access, folderID, sourceID string) (string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var found string
	err = tx.QueryRow(ctx, `SELECT id::text FROM knowledge.folders WHERE id = $1::uuid`, folderID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("knowledge: delete source: %w", err)
	}

	var blobKey string
	err = tx.QueryRow(ctx, `
		SELECT blob_key FROM knowledge.sources
		WHERE id = $1::uuid AND folder_id = $2::uuid`, sourceID, folderID).Scan(&blobKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("knowledge: delete source: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		DELETE FROM knowledge.sources
		WHERE id = $1::uuid AND folder_id = $2::uuid`, sourceID, folderID)
	if err != nil {
		return "", fmt.Errorf("knowledge: delete source: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", app.ErrGone
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.SourceDelete,
		Outcome:  audit.Success,
		TargetID: sourceID,
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return blobKey, nil
}

// FinishEnrichment ends the run of an indexing source. It needs no access:
// the ending must work after the person lost it.
func (s Store) FinishEnrichment(ctx context.Context, sourceID, runID string) error {
	if s.Pool == nil {
		return fmt.Errorf("knowledge: no database")
	}
	_, err := s.Pool.Exec(ctx, `SELECT knowledge.finish_enrichment($1::uuid, $2::uuid)`, sourceID, runID)
	return err
}

// CheckEnrich tells whether the run is live, the person may edit its source
// and the distill route is shared, and when readChunk is set reads the first
// chunk from fromSeq that has no prefix yet.
func (s Store) CheckEnrich(ctx context.Context, access app.Access, sourceID, runID string, fromSeq int, readChunk bool) (app.EnrichCheck, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.EnrichCheck{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var check app.EnrichCheck
	var revision int
	var title string
	err = tx.QueryRow(ctx, `
		SELECT source.revision, source.title,
		       identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
		FROM knowledge.sources AS source
		JOIN knowledge.folders AS folder ON folder.id = source.folder_id
		WHERE source.id = $1::uuid AND source.enrich_run = $2::uuid`, sourceID, runID).Scan(&revision, &title, &check.MayEdit)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.EnrichCheck{}, nil
	}
	if err != nil {
		return app.EnrichCheck{}, denied(err)
	}
	check.Live = true
	if check.MayEdit && s.SharedRoute != nil {
		if check.Route, err = s.SharedRoute(ctx, tx, app.DistillRoute); err != nil {
			return app.EnrichCheck{}, err
		}
	}
	if readChunk && check.Route {
		// Each statement has its own snapshot, so the run is matched again: a
		// source deleted and added again with the same id and revision has
		// another run or none, and its text is never returned.
		chunk := app.EnrichChunk{Revision: revision, Title: title}
		err = tx.QueryRow(ctx, `
			SELECT chunk.seq, chunk.heading_path, chunk.body
			FROM knowledge.chunks AS chunk
			JOIN knowledge.sources AS source ON source.id = chunk.source_id
			WHERE chunk.source_id = $1::uuid AND source.enrich_run = $2::uuid AND chunk.revision = $3
			  AND chunk.seq >= $4 AND chunk.seq < $5 AND chunk.context_prefix = ''
			ORDER BY chunk.seq LIMIT 1`, sourceID, runID, revision, fromSeq, app.EnrichCap).Scan(&chunk.Seq, &chunk.HeadingPath, &chunk.Body)
		switch {
		case err == nil:
			check.Chunk = &chunk
		case !errors.Is(err, pgx.ErrNoRows):
			return app.EnrichCheck{}, denied(err)
		}
	}
	// Commit now, so no transaction stays open during the calls that follow.
	if err := tx.Commit(ctx); err != nil {
		return app.EnrichCheck{}, err
	}
	return check, nil
}

// WriteEnrich stores the prefix of one chunk, with its vector when one is
// given, while the run is live and the person may edit its source. It writes
// no source column, so every row version a worker holds stays valid. It does
// not run through InTx: a changed model is an answer here, not a retry.
func (s Store) WriteEnrich(ctx context.Context, access app.Access, sourceID, runID string, chunk app.EnrichChunk, prefix string, vector []float32, model string) (app.EnrichWrite, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// FOR SHARE applies sources_update, so only an editor's live run locks the row.
	err = tx.QueryRow(ctx, `
		SELECT 1 FROM knowledge.sources WHERE id = $1::uuid AND enrich_run = $2::uuid FOR SHARE`,
		sourceID, runID).Scan(new(int))
	if errors.Is(err, pgx.ErrNoRows) {
		return app.EnrichRunGone, nil
	}
	if err != nil {
		return "", denied(err)
	}
	var tag pgconn.CommandTag
	if vector != nil {
		tag, err = tx.Exec(ctx, `
			UPDATE knowledge.chunks
			SET context_prefix = $4, embedding = NULLIF($5, '')::halfvec(1024), embedding_model = $6
			WHERE source_id = $1::uuid AND revision = $2 AND seq = $3 AND context_prefix = ''`,
			sourceID, chunk.Revision, chunk.Seq, prefix, formatHalfvec(vector), model)
	} else {
		// A prefix alone never lands on a vector made without it.
		tag, err = tx.Exec(ctx, `
			UPDATE knowledge.chunks SET context_prefix = $4
			WHERE source_id = $1::uuid AND revision = $2 AND seq = $3 AND context_prefix = '' AND embedding IS NULL`,
			sourceID, chunk.Revision, chunk.Seq, prefix)
	}
	if oneEmbeddingModel(err) {
		return app.EnrichModelMoved, nil
	}
	if err != nil {
		return "", denied(err)
	}
	if tag.RowsAffected() == 0 {
		var there bool
		err = tx.QueryRow(ctx, `
			SELECT context_prefix <> '' FROM knowledge.chunks
			WHERE source_id = $1::uuid AND revision = $2 AND seq = $3`,
			sourceID, chunk.Revision, chunk.Seq).Scan(&there)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return app.EnrichRunGone, nil
		case err != nil:
			return "", denied(err)
		case there:
			return app.EnrichPrefixThere, nil
		default:
			return app.EnrichModelMoved, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", denied(err)
	}
	return app.EnrichWritten, nil
}

// NextEnrich queues the next slice and completes this job in one commit. False means no live run or no chunk left.
// ctx must be the job's own: River reads its client from it.
func (s Store) NextEnrich(ctx context.Context, access app.Access, job *river.Job[app.EnrichJobArgs], fromSeq int) (bool, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var revision int
	err = tx.QueryRow(ctx, `
		SELECT revision FROM knowledge.sources WHERE id = $1::uuid AND enrich_run = $2::uuid FOR SHARE`,
		job.Args.SourceID, job.Args.RunID).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, denied(err)
	}
	var left bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM knowledge.chunks
			WHERE source_id = $1::uuid AND revision = $2 AND seq >= $3 AND seq < $4 AND context_prefix = '')`,
		job.Args.SourceID, revision, fromSeq, app.EnrichCap).Scan(&left); err != nil {
		return false, denied(err)
	}
	if !left {
		return false, nil
	}
	next := job.Args
	next.FromSeq = fromSeq
	if _, err := s.Enqueuer.InsertTx(ctx, tx, next, nil); err != nil {
		return false, fmt.Errorf("knowledge: enrichment enqueue: %w", err)
	}
	if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job); err != nil {
		return false, fmt.Errorf("knowledge: complete slice: %w", err)
	}
	return true, tx.Commit(ctx)
}
