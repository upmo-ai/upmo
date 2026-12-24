//go:build integration

package migrate_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	sumA        = "-- +goose Up\nCREATE TABLE sum_a (id int);\n-- +goose Down\nDROP TABLE sum_a;\n"
	sumAChanged = "-- +goose Up\nCREATE TABLE sum_a (id bigint);\n-- +goose Down\nDROP TABLE sum_a;\n"
	sumB        = "-- +goose Up\nCREATE TABLE sum_b (id int);\n"
	sumBChanged = "-- +goose Up\nCREATE TABLE sum_b (id bigint);\n"
)

type checksumRow struct {
	version int64
	file    string
	sum     string
}

func files(m map[string]string) fstest.MapFS {
	out := fstest.MapFS{}
	for name, body := range m {
		out[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return out
}

func hexSum(body string) string {
	s := sha256.Sum256([]byte(body))
	return hex.EncodeToString(s[:])
}

func checksumCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func checksumRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []checksumRow {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT version_id, file, sha256 FROM alpha.goose_checksums ORDER BY version_id`)
	if err != nil {
		t.Fatalf("read checksums: %v", err)
	}
	defer rows.Close()
	var out []checksumRow
	for rows.Next() {
		var r checksumRow
		if err := rows.Scan(&r.version, &r.file, &r.sum); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantRows(t *testing.T, got []checksumRow, want ...checksumRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("checksum rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("checksum rows = %v, want %v", got, want)
		}
	}
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("want error %q, got %v", want, err)
	}
}

func upA(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumA})); err != nil {
		t.Fatal(err)
	}
}

func TestUpRecordsChecksums(t *testing.T) {
	pool := pgtest.New(t)
	ctx := checksumCtx(t)

	upA(t, ctx, pool)
	row := checksumRow{1, "00001_a.sql", hexSum(sumA)}
	wantRows(t, checksumRows(t, ctx, pool), row)

	upA(t, ctx, pool)
	wantRows(t, checksumRows(t, ctx, pool), row)
}

func TestUpRefusesChangedFile(t *testing.T) {
	t.Run("first file", func(t *testing.T) {
		pool := pgtest.New(t)
		ctx := checksumCtx(t)
		upA(t, ctx, pool)

		err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumAChanged}))
		wantErr(t, err, "migrate: alpha: 00001_a.sql changed after it was applied; rebuild the database")
		var typ string
		if err := pool.QueryRow(ctx, `SELECT data_type FROM information_schema.columns WHERE table_name = 'sum_a' AND column_name = 'id'`).Scan(&typ); err != nil {
			t.Fatal(err)
		}
		if typ != "integer" {
			t.Fatalf("sum_a.id = %s, want integer", typ)
		}
		wantRows(t, checksumRows(t, ctx, pool), checksumRow{1, "00001_a.sql", hexSum(sumA)})
	})

	t.Run("second file", func(t *testing.T) {
		pool := pgtest.New(t)
		ctx := checksumCtx(t)
		if err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumA, "00002_b.sql": sumB})); err != nil {
			t.Fatal(err)
		}
		err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumA, "00002_b.sql": sumBChanged}))
		wantErr(t, err, "migrate: alpha: 00002_b.sql changed after it was applied; rebuild the database")
	})
}

func TestUpRefusesMissingChecksum(t *testing.T) {
	const want = "migrate: alpha: no checksum for applied migration 00001_a.sql; rebuild the database"
	for name, stmt := range map[string]string{
		"row deleted":   `DELETE FROM alpha.goose_checksums`,
		"table dropped": `DROP TABLE alpha.goose_checksums`,
	} {
		t.Run(name, func(t *testing.T) {
			pool := pgtest.New(t)
			ctx := checksumCtx(t)
			upA(t, ctx, pool)
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
			err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumA}))
			wantErr(t, err, want)
		})
	}
}

func TestUpRecordsNewFile(t *testing.T) {
	pool := pgtest.New(t)
	ctx := checksumCtx(t)
	upA(t, ctx, pool)

	if err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumA, "00002_b.sql": sumB})); err != nil {
		t.Fatal(err)
	}
	wantRows(t, checksumRows(t, ctx, pool),
		checksumRow{1, "00001_a.sql", hexSum(sumA)},
		checksumRow{2, "00002_b.sql", hexSum(sumB)},
	)
}

func TestUpRefusesMissingFile(t *testing.T) {
	pool := pgtest.New(t)
	ctx := checksumCtx(t)
	upA(t, ctx, pool)

	err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00002_b.sql": sumB}))
	wantErr(t, err, "migrate: alpha: applied migration 00001_a.sql has no file; rebuild the database")
}

func TestUpRecordsAppliedVersionsWhenGooseFails(t *testing.T) {
	pool := pgtest.New(t)
	ctx := checksumCtx(t)

	err := migrate.Up(ctx, pool, "alpha", files(map[string]string{
		"00001_a.sql":   sumA,
		"00002_bad.sql": "-- +goose Up\nSELECT * FROM nope;\n",
	}))
	if err == nil || !strings.Contains(err.Error(), "migrate: up alpha") {
		t.Fatalf("want error containing %q, got %v", "migrate: up alpha", err)
	}
	wantRows(t, checksumRows(t, ctx, pool), checksumRow{1, "00001_a.sql", hexSum(sumA)})

	fixed := "-- +goose Up\nSELECT 1;\n"
	if err := migrate.Up(ctx, pool, "alpha", files(map[string]string{"00001_a.sql": sumA, "00002_bad.sql": fixed})); err != nil {
		t.Fatal(err)
	}
	wantRows(t, checksumRows(t, ctx, pool),
		checksumRow{1, "00001_a.sql", hexSum(sumA)},
		checksumRow{2, "00002_bad.sql", hexSum(fixed)},
	)
}

func TestUpAfterGooseDownKeepsOneRow(t *testing.T) {
	pool := pgtest.New(t)
	ctx := checksumCtx(t)
	upA(t, ctx, pool)

	db := stdlib.OpenDB(*pool.Config().ConnConfig)
	t.Cleanup(func() { _ = db.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files(map[string]string{"00001_a.sql": sumA}),
		goose.WithTableName("alpha.goose_db_version"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatal(err)
	}

	upA(t, ctx, pool)
	wantRows(t, checksumRows(t, ctx, pool), checksumRow{1, "00001_a.sql", hexSum(sumA)})
}
