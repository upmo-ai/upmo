//go:build integration

package brainops

import (
	"context"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/snapshot"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestFeature_UPM354_MigrateAllSeedsSnapshot(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := MigrateAll(ctx, owner); err != nil {
		t.Fatalf("MigrateAll: %v", err)
	}
	_, snapAsOf, snapRows, err := snapshot.Load()
	if err != nil {
		t.Fatal(err)
	}
	var storedAsOf time.Time
	if err := owner.QueryRow(ctx, `SELECT as_of FROM gateway.catalog_meta WHERE id = 1`).Scan(&storedAsOf); err != nil {
		t.Fatal(err)
	}
	if !storedAsOf.UTC().Equal(snapAsOf) {
		t.Fatalf("catalog_meta.as_of = %v, want %v", storedAsOf, snapAsOf)
	}
	var count int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM gateway.prices`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(snapRows) {
		t.Fatalf("gateway.prices row count = %d, want %d", count, len(snapRows))
	}
}

func TestMigrateAllRefusesChangedAppliedFile(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := MigrateAll(ctx, owner); err != nil {
		t.Fatalf("MigrateAll: %v", err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.goose_checksums SET sha256 = 'x' WHERE version_id = 1`); err != nil {
		t.Fatal(err)
	}
	err := MigrateAll(ctx, owner)
	const want = "migrate: tasks: 00001_tasks.sql changed after it was applied; rebuild the database"
	if err == nil || err.Error() != want {
		t.Fatalf("want error %q, got %v", want, err)
	}
}

func TestPrepareSchemasAtSubsetVersionOneWithRiver(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := PrepareSchemasAt(ctx, owner, map[string]int64{
		"audit":    1,
		"platform": 1,
		"agents":   1,
	}); err != nil {
		t.Fatalf("PrepareSchemasAt: %v", err)
	}
	var riverJob *string
	if err := owner.QueryRow(ctx, `SELECT to_regclass('platform.river_job')::text`).Scan(&riverJob); err != nil {
		t.Fatal(err)
	}
	if riverJob == nil {
		t.Fatal("platform.river_job missing after PrepareSchemasAt")
	}
	var riverMigSelect bool
	if err := owner.QueryRow(ctx, `SELECT has_table_privilege('upmo_app', 'platform.river_migration', 'SELECT')`).Scan(&riverMigSelect); err != nil {
		t.Fatal(err)
	}
	if riverMigSelect {
		t.Fatal("upmo_app has SELECT on platform.river_migration, want false")
	}
	var checksumPriv bool
	if err := owner.QueryRow(ctx, `SELECT has_table_privilege('upmo_app', 'platform.goose_checksums', 'SELECT, INSERT, UPDATE, DELETE')`).Scan(&checksumPriv); err != nil {
		t.Fatal(err)
	}
	if checksumPriv {
		t.Fatal("upmo_app has a privilege on platform.goose_checksums, want none")
	}
	var auditSums int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.goose_checksums`).Scan(&auditSums); err != nil {
		t.Fatal(err)
	}
	if auditSums != 1 {
		t.Fatalf("audit.goose_checksums rows = %d, want 1", auditSums)
	}
}
