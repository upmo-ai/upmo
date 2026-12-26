package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/notices"
)

// LimitNoticeArgs is the River payload that sends due spend limit notices once.
type LimitNoticeArgs struct{}

func (LimitNoticeArgs) Kind() string { return "gateway_limit_notices" }

// LimitNoticeDeps provides the owner pool and the identity and notice ports
// the spend limit notice job uses.
type LimitNoticeDeps struct {
	Owner            *pgxpool.Pool
	TimeZone         func(ctx context.Context) (string, error)
	ActiveUser       func(ctx context.Context, userID string) (bool, error)
	SettingsManagers func(ctx context.Context) ([]string, error)
	Notify           func(ctx context.Context, tx pgx.Tx, userID, kind, title string) error
	Now              func() time.Time
	Log              *slog.Logger
}

type limitNoticeWorker struct {
	river.WorkerDefaults[LimitNoticeArgs]
	deps LimitNoticeDeps
}

// AddLimitNotifier registers the worker that sends the 80% and 100% spend
// limit notices. It runs on the owner pool.
func AddLimitNotifier(workers *river.Workers, deps LimitNoticeDeps) {
	river.AddWorker(workers, &limitNoticeWorker{deps: deps})
}

func (w *limitNoticeWorker) Work(ctx context.Context, _ *river.Job[LimitNoticeArgs]) error {
	return SendLimitNoticesOnce(ctx, w.deps)
}

// LimitNoticePeriodic runs the spend limit notices every minute, including at startup.
func LimitNoticePeriodic() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(time.Minute),
		func() (river.JobArgs, *river.InsertOpts) { return LimitNoticeArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}

// SendLimitNoticesOnce sends each workspace and person notice due for the
// current period, at most once per threshold and limit amount. One subject's
// failure is logged and the others still run; the job then returns it.
func SendLimitNoticesOnce(ctx context.Context, deps LimitNoticeDeps) error {
	if deps.Owner == nil || deps.Notify == nil {
		return fmt.Errorf("gateway: limit notices need a database and a notifier")
	}
	loc := time.UTC
	if deps.TimeZone != nil {
		zone, err := deps.TimeZone(ctx)
		if err != nil {
			return err
		}
		if zone != "" {
			if loc, err = time.LoadLocation(zone); err != nil {
				return err
			}
		}
	}
	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	period := domain.PeriodStart(now, loc)
	subjects, err := postgres.LimitSubjects(ctx, deps.Owner, period)
	if err != nil {
		return err
	}
	logger := deps.Log
	if logger == nil {
		logger = slog.Default()
	}
	var errs []error
	for _, s := range subjects {
		if err := sendLimitNotice(ctx, deps, s, period); err != nil {
			logger.ErrorContext(ctx, "gateway limit notice failed", "kind", s.Kind, "subject_id", s.SubjectID, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sendLimitNotice inserts the subject's marker and its notices in one
// transaction, so a marker never stands without its notices.
func sendLimitNotice(ctx context.Context, deps LimitNoticeDeps, s postgres.LimitSubject, period time.Time) error {
	threshold := domain.LimitThreshold(s.Limit, s.Spent, s.Refused)
	if threshold == 0 {
		return nil
	}
	// With nobody to tell, no marker is written, so a later run still sends it.
	recipients, err := limitRecipients(ctx, deps, s)
	if err != nil || len(recipients) == 0 {
		return err
	}
	tx, err := deps.Owner.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	added, err := postgres.MarkLimitNoticeTx(ctx, tx, s.Kind, s.SubjectID, period, threshold, *s.Limit)
	if err != nil || !added {
		return err
	}
	kind := notices.KindLimitNear
	if threshold == 100 {
		kind = notices.KindLimitReached
		// The reached notice says more than the near one, so none follows it.
		if _, err := postgres.MarkLimitNoticeTx(ctx, tx, s.Kind, s.SubjectID, period, 80, *s.Limit); err != nil {
			return err
		}
	}
	title := limitNoticeTitle(s.Kind, threshold, *s.Limit, period)
	for _, userID := range recipients {
		if err := deps.Notify(ctx, tx, userID, kind, title); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// limitRecipients is the person for a person row when they are joined and
// enabled, and every settings manager for the workspace row.
func limitRecipients(ctx context.Context, deps LimitNoticeDeps, s postgres.LimitSubject) ([]string, error) {
	if s.Kind == domain.LimitWorkspace {
		if deps.SettingsManagers == nil {
			return nil, nil
		}
		return deps.SettingsManagers(ctx)
	}
	if deps.ActiveUser == nil {
		return nil, nil
	}
	active, err := deps.ActiveUser(ctx, s.SubjectID)
	if err != nil || !active {
		return nil, err
	}
	return []string{s.SubjectID}, nil
}

// limitNoticeTitle names the limit amount, which every member can read, and
// never a spend figure.
func limitNoticeTitle(kind string, threshold int, limit int64, period time.Time) string {
	amount := usdAmount(limit)
	resets := period.AddDate(0, 1, 0).Format("January 2")
	switch {
	case kind == domain.LimitWorkspace && threshold == 100:
		return fmt.Sprintf("The workspace's %s monthly spend limit is reached. It resets on %s.", amount, resets)
	case kind == domain.LimitWorkspace:
		return fmt.Sprintf("80%% of the workspace's %s monthly spend limit is used.", amount)
	case threshold == 100:
		return fmt.Sprintf("Your %s monthly spend limit is reached. It resets on %s.", amount, resets)
	default:
		return fmt.Sprintf("80%% of your %s monthly spend limit is used.", amount)
	}
}

// usdAmount formats non-negative micro-USD with two decimals, or up to six
// when the amount needs them: $50.00, $0.00001.
func usdAmount(micro int64) string {
	full := fmt.Sprintf("%d.%06d", micro/1_000_000, micro%1_000_000)
	dot := strings.IndexByte(full, '.')
	return "$" + full[:dot+3] + strings.TrimRight(full[dot+3:], "0")
}
