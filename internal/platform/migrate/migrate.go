package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// schemaName is a Postgres identifier we interpolate ourselves, so it has to
// be a plain name. Product SQL stays schema-qualified and does not use
// search_path.
var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// KnownSchemas is the fixed allowlist of schemas whose Goose migration heads
// SchemaVersions reports when present.
var KnownSchemas = []string{
	"audit",
	"identity",
	"memory",
	"knowledge",
	"tasks",
	"chat",
	"decisions",
	"artifacts",
	"runtime",
	"gateway",
	"notices",
	"agents",
	"platform",
}

// SchemaVersions returns the applied head migration version for each schema in
// KnownSchemas whose goose_db_version table exists.
func SchemaVersions(ctx context.Context, pool *pgxpool.Pool) (map[string]int64, error) {
	return schemaVersions(ctx, pool, KnownSchemas)
}

func schemaVersions(ctx context.Context, pool *pgxpool.Pool, allow []string) (map[string]int64, error) {
	allowed := make(map[string]bool, len(allow))
	for _, s := range allow {
		if !schemaName.MatchString(s) {
			return nil, fmt.Errorf("migrate: schema name %q", s)
		}
		allowed[s] = true
	}
	rows, err := pool.Query(ctx, `
		SELECT table_schema
		FROM information_schema.tables
		WHERE table_name = 'goose_db_version'
		  AND table_schema = ANY($1)
		ORDER BY table_schema`, allow)
	if err != nil {
		return nil, fmt.Errorf("migrate: list version tables: %w", err)
	}
	var present []string
	for rows.Next() {
		var schema string
		if err := rows.Scan(&schema); err != nil {
			rows.Close()
			return nil, fmt.Errorf("migrate: scan schema: %w", err)
		}
		if allowed[schema] {
			present = append(present, schema)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("migrate: list version tables: %w", err)
	}
	rows.Close()

	versions := make(map[string]int64, len(present))
	for _, schema := range present {
		var version int64
		// schema is checked against the fixed allowlist and sanitized as an identifier.
		query := "SELECT COALESCE(max(version_id), 0) FROM " + pgx.Identifier{schema}.Sanitize() + ".goose_db_version WHERE is_applied AND version_id > 0"
		if err := pool.QueryRow(ctx, query).Scan(&version); err != nil {
			return nil, fmt.Errorf("migrate: version %s: %w", schema, err)
		}
		versions[schema] = version
	}
	return versions, nil
}

// Up creates the schema, then applies that context's migrations and nothing
// else. The version table is <schema>.goose_db_version.
func Up(ctx context.Context, pool *pgxpool.Pool, schema string, files fs.FS) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: lock: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(7480197)); err != nil {
		return fmt.Errorf("migrate: lock: %w", err)
	}
	defer func() { _, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", int64(7480197)) }()
	if err := createSchema(ctx, conn, schema); err != nil {
		return err
	}

	provider, db, err := open(ctx, pool, schema, files)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	sources := provider.ListSources()
	if err := verify(ctx, pool, schema, files, sources); err != nil {
		return err
	}
	_, upErr := provider.Up(ctx)
	if upErr != nil {
		upErr = fmt.Errorf("migrate: up %s: %w", schema, upErr)
	}
	// Record even after a failed Up, so the versions that did apply are not
	// refused as "no checksum" on the next start.
	return errors.Join(upErr, record(ctx, pool, schema, files, sources))
}

// Record stores the SHA-256 of each applied migration file in
// <schema>.goose_checksums, so a later Up refuses a file changed after it was
// applied. Existing rows are never overwritten.
func Record(ctx context.Context, pool *pgxpool.Pool, schema string, files fs.FS) error {
	provider, db, err := open(ctx, pool, schema, files)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return record(ctx, pool, schema, files, provider.ListSources())
}

func record(ctx context.Context, pool *pgxpool.Pool, schema string, files fs.FS, sources []*goose.Source) error {
	table := pgx.Identifier{schema, "goose_checksums"}.Sanitize()
	applied, err := appliedVersions(ctx, pool, schema)
	if err != nil {
		return fmt.Errorf("migrate: record %s: %w", schema, err)
	}
	bySource := make(map[int64]*goose.Source, len(sources))
	for _, s := range sources {
		bySource[s.Version] = s
	}
	names := make([]string, 0, len(applied))
	sums := make([]string, 0, len(applied))
	for _, v := range applied {
		src, ok := bySource[v]
		if !ok {
			return fmt.Errorf("migrate: record %s: applied version %d has no file", schema, v)
		}
		sum, err := fileSum(files, src.Path)
		if err != nil {
			return fmt.Errorf("migrate: record %s: %w", schema, err)
		}
		names = append(names, src.Path)
		sums = append(sums, sum)
	}
	if _, err := pool.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+table+" (version_id bigint PRIMARY KEY, file text NOT NULL, sha256 text NOT NULL)"); err != nil {
		return fmt.Errorf("migrate: record %s: %w", schema, err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE version_id <> ALL($1)", applied); err != nil {
		return fmt.Errorf("migrate: record %s: %w", schema, err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO "+table+" (version_id, file, sha256) SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[]) ON CONFLICT (version_id) DO NOTHING", applied, names, sums); err != nil {
		return fmt.Errorf("migrate: record %s: %w", schema, err)
	}
	return nil
}

// verify refuses before goose runs when an applied migration has no checksum
// row, no file, or a file whose bytes changed since it was applied.
func verify(ctx context.Context, pool *pgxpool.Pool, schema string, files fs.FS, sources []*goose.Source) error {
	applied, err := appliedVersions(ctx, pool, schema)
	if err != nil {
		return fmt.Errorf("migrate: verify %s: %w", schema, err)
	}
	if len(applied) == 0 {
		return nil
	}
	type row struct{ file, sum string }
	recorded := map[int64]row{}
	table := pgx.Identifier{schema, "goose_checksums"}.Sanitize()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
		return fmt.Errorf("migrate: verify %s: %w", schema, err)
	}
	if exists {
		rows, err := pool.Query(ctx, "SELECT version_id, file, sha256 FROM "+table)
		if err != nil {
			return fmt.Errorf("migrate: verify %s: %w", schema, err)
		}
		var v int64
		var r row
		if _, err := pgx.ForEachRow(rows, []any{&v, &r.file, &r.sum}, func() error {
			recorded[v] = r
			return nil
		}); err != nil {
			return fmt.Errorf("migrate: verify %s: %w", schema, err)
		}
	}
	bySource := make(map[int64]*goose.Source, len(sources))
	for _, s := range sources {
		bySource[s.Version] = s
	}
	for _, v := range applied {
		src, hasFile := bySource[v]
		r, hasRow := recorded[v]
		switch {
		case !hasRow && hasFile:
			return fmt.Errorf("migrate: %s: no checksum for applied migration %s; rebuild the database", schema, src.Path)
		case !hasRow:
			return fmt.Errorf("migrate: %s: no checksum for applied migration version %d; rebuild the database", schema, v)
		case !hasFile:
			return fmt.Errorf("migrate: %s: applied migration %s has no file; rebuild the database", schema, r.file)
		}
		sum, err := fileSum(files, src.Path)
		if err != nil {
			return fmt.Errorf("migrate: verify %s: %w", schema, err)
		}
		if sum != r.sum {
			return fmt.Errorf("migrate: %s: %s changed after it was applied; rebuild the database", schema, src.Path)
		}
	}
	return nil
}

// appliedVersions lists the applied versions in ascending order, or none when
// the version table does not exist yet.
func appliedVersions(ctx context.Context, pool *pgxpool.Pool, schema string) ([]int64, error) {
	table := pgx.Identifier{schema, "goose_db_version"}.Sanitize()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
		return nil, err
	}
	applied := []int64{}
	if !exists {
		return applied, nil
	}
	rows, err := pool.Query(ctx, "SELECT DISTINCT version_id FROM "+table+" WHERE is_applied AND version_id > 0 ORDER BY version_id")
	if err != nil {
		return nil, err
	}
	var v int64
	_, err = pgx.ForEachRow(rows, []any{&v}, func() error {
		applied = append(applied, v)
		return nil
	})
	return applied, err
}

func fileSum(files fs.FS, name string) (string, error) {
	b, err := fs.ReadFile(files, name)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Down runs the migrations back to zero, then drops the schema so the version
// table goes with it.
func Down(ctx context.Context, pool *pgxpool.Pool, schema string, files fs.FS) error {
	provider, db, err := open(ctx, pool, schema, files)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if _, err := provider.DownTo(ctx, 0); err != nil {
		return fmt.Errorf("migrate: down %s: %w", schema, err)
	}
	if _, err := pool.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
		return fmt.Errorf("migrate: drop schema %s: %w", schema, err)
	}
	return nil
}

func open(ctx context.Context, pool *pgxpool.Pool, schema string, files fs.FS) (*goose.Provider, *sql.DB, error) {
	if !schemaName.MatchString(schema) {
		return nil, nil, fmt.Errorf("migrate: schema name %q", schema)
	}
	db := stdlib.OpenDB(*pool.Config().ConnConfig)
	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		db,
		files,
		goose.WithTableName(schema+".goose_db_version"),
	)
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("migrate: provider %s: %w", schema, err)
	}
	return provider, db, nil
}

func createSchema(ctx context.Context, conn *pgxpool.Conn, schema string) error {
	if !schemaName.MatchString(schema) {
		return fmt.Errorf("migrate: schema name %q", schema)
	}
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+quoted); err != nil {
		return fmt.Errorf("migrate: create schema %s: %w", schema, err)
	}
	return nil
}
