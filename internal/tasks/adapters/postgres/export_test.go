package postgres

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/app"
)

// CountAutomationOpens exposes the daily count at a fixed instant.
var CountAutomationOpens = countAutomationOpens

// SpendUpdateSQL is the production spend write. Tests run this statement directly.
func SpendUpdateSQL() string { return spendUpdateSQL }

// RecordUpdateSQL is the production passes write. Tests run this statement directly.
func RecordUpdateSQL() string { return recordUpdateSQL }

// AdmitExistingRunTx exposes admitExistingRun for integration testing on a staged transaction.
func AdmitExistingRunTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, callerUUID uuid.UUID, hasTask bool, taskUUID, runUUID uuid.UUID) (app.Run, error) {
	return admitExistingRun(ctx, tx, enqueuer, callerUUID, hasTask, taskUUID, runUUID)
}

// FinalizeKeyForTest exposes finalizeKey so a test can finalize a stale claim.
func (s Scheduler) FinalizeKeyForTest(ctx context.Context, due DueAutomation, key string) error {
	return s.finalizeKey(ctx, due, key)
}
