//go:build integration

package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/notices"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	limitOwnerID    = "11111111-1111-4111-8111-111111111111"
	limitAdminID    = "22222222-2222-4222-8222-222222222222"
	limitMemberID   = "33333333-3333-4333-8333-333333333333"
	limitOtherID    = "44444444-4444-4444-8444-444444444444"
	limitDisabledID = "55555555-5555-4555-8555-555555555555"
)

var (
	limitNow    = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	limitPeriod = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
)

type sentNotice struct{ kind, title string }

type limitRig struct {
	t     *testing.T
	owner *pgxpool.Pool
	deps  LimitNoticeDeps
	mu    sync.Mutex
	fail  string // a recipient whose notice insert fails
}

// newLimitRig starts with the owner, the one settings manager an install
// always has, two members and a disabled member.
func newLimitRig(t *testing.T) *limitRig {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	migrateWithIdentity(t, owner)
	if err := migrate.Up(ctx, owner, notices.Schema, notices.Migrations()); err != nil {
		t.Fatal(err)
	}
	r := &limitRig{t: t, owner: owner}
	r.addUser(limitOwnerID, "owner", false)
	r.addUser(limitMemberID, "member", false)
	r.addUser(limitOtherID, "member", false)
	r.addUser(limitDisabledID, "member", true)
	r.deps = LimitNoticeDeps{
		Owner:    owner,
		TimeZone: func(context.Context) (string, error) { return "UTC", nil },
		ActiveUser: func(ctx context.Context, userID string) (bool, error) {
			return identity.ActiveUser(ctx, owner, userID)
		},
		SettingsManagers: func(ctx context.Context) ([]string, error) {
			return identity.SettingsManagers(ctx, owner)
		},
		Notify: r.notify,
		Now:    func() time.Time { return limitNow },
		Log:    slog.New(slog.DiscardHandler),
	}
	return r
}

func (r *limitRig) notify(ctx context.Context, tx pgx.Tx, userID, kind, title string) error {
	r.mu.Lock()
	fail := r.fail
	r.mu.Unlock()
	if userID == fail {
		return errors.New("notice insert fails")
	}
	_, err := notices.InsertTx(ctx, tx, uuid.MustParse(userID), kind, title, nil)
	return err
}

func (r *limitRig) addUser(id, role string, disabled bool) {
	r.t.Helper()
	email := id[:8] + "@example.com"
	if _, err := r.owner.Exec(context.Background(), `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at, disabled_at)
		SELECT $1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, roles.id, now(), CASE WHEN $4::boolean THEN now() END
		FROM identity.roles AS roles WHERE roles.key = $3`, id, email, role, disabled); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) setLimit(kind, subjectID string, amount int64) {
	r.t.Helper()
	if _, err := r.owner.Exec(context.Background(), `
		INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd)
		VALUES ($1, NULLIF($2, '')::uuid, $3)
		ON CONFLICT (kind, subject_id) DO UPDATE SET amount_micro_usd = EXCLUDED.amount_micro_usd`,
		kind, subjectID, amount); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) setSpent(kind, subjectID string, period time.Time, spent int64) {
	r.t.Helper()
	if _, err := r.owner.Exec(context.Background(), `
		INSERT INTO gateway.usage_spend (kind, subject_id, period_start, spent_micro_usd)
		VALUES ($1, NULLIF($2, '')::uuid, $3::date, $4)
		ON CONFLICT (kind, subject_id, period_start) DO UPDATE SET spent_micro_usd = EXCLUDED.spent_micro_usd`,
		kind, subjectID, period.Format("2006-01-02"), spent); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) run(want error) {
	r.t.Helper()
	if err := SendLimitNoticesOnce(context.Background(), r.deps); (err != nil) != (want != nil) {
		r.t.Fatalf("SendLimitNoticesOnce = %v, want error %t", err, want != nil)
	}
}

func (r *limitRig) notices(userID string) []sentNotice {
	r.t.Helper()
	rows, err := r.owner.Query(context.Background(), `
		SELECT kind, title FROM notices.notifications WHERE user_id = $1::uuid ORDER BY created_at, id`, userID)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []sentNotice
	for rows.Next() {
		var n sentNotice
		if err := rows.Scan(&n.kind, &n.title); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *limitRig) expect(userID string, want ...sentNotice) {
	r.t.Helper()
	if got := r.notices(userID); !slices.Equal(got, want) {
		r.t.Fatalf("notices for %s = %+v, want %+v", userID[:8], got, want)
	}
}

// markers lists the stored thresholds and amounts for one subject.
func (r *limitRig) markers(kind, subjectID string) []string {
	r.t.Helper()
	rows, err := r.owner.Query(context.Background(), `
		SELECT period_start::text || ' ' || threshold || ' ' || limit_micro_usd
		FROM gateway.usage_notices
		WHERE kind = $1 AND subject_id IS NOT DISTINCT FROM NULLIF($2, '')::uuid
		ORDER BY 1`, kind, subjectID)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func near(amount string) sentNotice {
	return sentNotice{"limit_near", fmt.Sprintf("80%% of your %s monthly spend limit is used.", amount)}
}

func reached(amount string) sentNotice {
	return sentNotice{"limit_reached", fmt.Sprintf("Your %s monthly spend limit is reached. It resets on January 1.", amount)}
}

func TestLimitNoticesOncePerThreshold(t *testing.T) {
	r := newLimitRig(t)
	r.setLimit(domain.LimitPerson, limitMemberID, 50_000_000)
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 39_999_999)
	r.run(nil)
	r.expect(limitMemberID)

	// 3.b: 80% sends one near notice, however often the job runs.
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 40_000_000)
	r.run(nil)
	r.run(nil)
	r.expect(limitMemberID, near("$50.00"))

	// 3.c: the limit is reached once; a raise under 80% of the new amount is
	// quiet; 80% of the new amount warns again.
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 50_000_000)
	r.run(nil)
	r.run(nil)
	r.expect(limitMemberID, near("$50.00"), reached("$50.00"))
	r.setLimit(domain.LimitPerson, limitMemberID, 100_000_000)
	r.run(nil)
	r.expect(limitMemberID, near("$50.00"), reached("$50.00"))
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 80_000_000)
	r.run(nil)
	r.expect(limitMemberID, near("$50.00"), reached("$50.00"), near("$100.00"))

	// 3.d: straight from nothing to the limit, under the default person limit:
	// one reached notice and the 80% marked so no near notice follows.
	r.setLimit(domain.LimitPersonDefault, "", 10_000_000)
	r.setSpent(domain.LimitPerson, limitOtherID, limitPeriod, 0)
	r.run(nil)
	r.expect(limitOtherID)
	r.setSpent(domain.LimitPerson, limitOtherID, limitPeriod, 10_000_000)
	r.run(nil)
	r.run(nil)
	r.expect(limitOtherID, reached("$10.00"))
	if got, want := r.markers(domain.LimitPerson, limitOtherID), []string{"2026-12-01 100 10000000", "2026-12-01 80 10000000"}; !slices.Equal(got, want) {
		t.Fatalf("markers = %q, want %q", got, want)
	}
	// The member's own limit still wins over the default.
	r.expect(limitMemberID, near("$50.00"), reached("$50.00"), near("$100.00"))
}

// TestRefusedCallSendsLimitReached: a refused call counts as reaching the
// limit it was refused at, and only that one.
func TestRefusedCallSendsLimitReached(t *testing.T) {
	r := newLimitRig(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.Login(t, r.owner, "upmo_gateway")}
	refuse := func(userID string) {
		t.Helper()
		_, err := store.Reserve(ctx, app.ReserveRequest{UserID: userID, Source: domain.SourceChat, Estimate: 50_000_000, PeriodStart: limitPeriod})
		var got domain.LimitReached
		if !errors.As(err, &got) || got.Kind != domain.LimitPerson {
			t.Fatalf("Reserve = %v, want a person LimitReached", err)
		}
	}

	// 3.e: refused at 1_000_000 of 50_000_000 spent.
	r.setLimit(domain.LimitPerson, limitMemberID, 50_000_000)
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 1_000_000)
	refuse(limitMemberID)
	r.run(nil)
	r.run(nil)
	r.expect(limitMemberID, reached("$50.00"))
	r.setLimit(domain.LimitPerson, limitMemberID, 60_000_000)
	r.run(nil)
	r.expect(limitMemberID, reached("$50.00"))

	// 3.e2: the first call of the month is refused with no spend row.
	r.setLimit(domain.LimitPerson, limitOtherID, 10)
	refuse(limitOtherID)
	var spent, held int64
	var refused *int64
	if err := r.owner.QueryRow(ctx, `
		SELECT spent_micro_usd, held_micro_usd, refused_limit_micro_usd
		FROM gateway.usage_spend
		WHERE kind = 'person' AND subject_id = $1::uuid AND period_start = $2::date`,
		limitOtherID, limitPeriod.Format("2006-01-02")).Scan(&spent, &held, &refused); err != nil {
		t.Fatal(err)
	}
	if spent != 0 || held != 0 || refused == nil || *refused != 10 {
		t.Fatalf("row spent=%d held=%d refused=%v, want 0 0 10", spent, held, refused)
	}
	r.run(nil)
	r.expect(limitOtherID, reached("$0.00001"))
	// The member's 1_000_000 above is seeded without a ledger, so only the new row is checked.
	mismatches, err := postgres.CheckSpend(ctx, r.owner, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mismatches {
		if m.SubjectID == limitOtherID {
			t.Fatalf("CheckSpend reports the refused row: %+v", m)
		}
	}
}

// TestLimitNoticesRace: two jobs on two connections, both past the same
// threshold at the same moment, send one notice.
func TestLimitNoticesRace(t *testing.T) {
	r := newLimitRig(t)
	r.setLimit(domain.LimitPerson, limitMemberID, 50_000_000)
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 50_000_000)

	second, err := pgxpool.NewWithConfig(context.Background(), r.owner.Config().Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	// Both jobs have their recipients before either starts its transaction.
	var arrived sync.WaitGroup
	arrived.Add(2)
	active := func(ctx context.Context, userID string) (bool, error) {
		arrived.Done()
		arrived.Wait()
		return identity.ActiveUser(ctx, r.owner, userID)
	}
	errs := make(chan error, 2)
	for _, pool := range []*pgxpool.Pool{r.owner, second} {
		deps := r.deps
		deps.Owner = pool
		deps.ActiveUser = active
		go func() { errs <- SendLimitNoticesOnce(context.Background(), deps) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	r.expect(limitMemberID, reached("$50.00"))
}

// TestWorkspaceLimitNotices: workspace notices go to every settings manager
// and nobody else; a person notice only to an active person; and only the
// current month counts.
func TestWorkspaceLimitNotices(t *testing.T) {
	r := newLimitRig(t)
	// The ceiling under the workspace limit is the limit in force.
	r.setLimit(domain.LimitWorkspace, "", 80_000_000)
	r.setLimit(domain.LimitCeiling, "", 50_000_000)
	r.setSpent(domain.LimitWorkspace, "", limitPeriod, 40_000_000)

	// 3.g: with no settings manager nothing is sent or marked, so the
	// managers there are later get it.
	managers := r.deps.SettingsManagers
	r.deps.SettingsManagers = func(context.Context) ([]string, error) { return nil, nil }
	r.run(nil)
	if got := r.markers(domain.LimitWorkspace, ""); len(got) != 0 {
		t.Fatalf("markers with no manager = %q, want none", got)
	}
	r.deps.SettingsManagers = managers
	r.addUser(limitAdminID, "admin", false)
	r.run(nil)
	wsNear := sentNotice{"limit_near", "80% of the workspace's $50.00 monthly spend limit is used."}
	wsReached := sentNotice{"limit_reached", "The workspace's $50.00 monthly spend limit is reached. It resets on January 1."}
	r.expect(limitOwnerID, wsNear)
	r.expect(limitAdminID, wsNear)
	r.expect(limitMemberID)
	r.setSpent(domain.LimitWorkspace, "", limitPeriod, 50_000_000)
	r.run(nil)
	r.expect(limitOwnerID, wsNear, wsReached)
	r.expect(limitAdminID, wsNear, wsReached)
	r.expect(limitMemberID)

	// 3.h: a disabled person gets no notice and no marker; last month's row at
	// 100% sends nothing.
	r.setLimit(domain.LimitPerson, limitDisabledID, 10)
	r.setSpent(domain.LimitPerson, limitDisabledID, limitPeriod, 10)
	r.setLimit(domain.LimitPerson, limitMemberID, 50_000_000)
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod.AddDate(0, -1, 0), 50_000_000)
	r.run(nil)
	r.expect(limitDisabledID)
	r.expect(limitMemberID)
	if got := r.markers(domain.LimitPerson, limitDisabledID); len(got) != 0 {
		t.Fatalf("markers for a disabled person = %q, want none", got)
	}
	if got := r.markers(domain.LimitPerson, limitMemberID); len(got) != 0 {
		t.Fatalf("markers for last month = %q, want none", got)
	}
}

// TestLimitNoticeFailureRollsBack: one subject's failing notice rolls back its
// marker, the other subject is still sent, and the job reports the failure.
func TestLimitNoticeFailureRollsBack(t *testing.T) {
	r := newLimitRig(t)
	r.setLimit(domain.LimitPersonDefault, "", 50_000_000)
	r.setSpent(domain.LimitPerson, limitMemberID, limitPeriod, 40_000_000)
	r.setSpent(domain.LimitPerson, limitOtherID, limitPeriod, 40_000_000)
	r.fail = limitMemberID
	r.run(errors.New("any"))
	r.expect(limitMemberID)
	r.expect(limitOtherID, near("$50.00"))
	if got := r.markers(domain.LimitPerson, limitMemberID); len(got) != 0 {
		t.Fatalf("markers after a failed notice = %q, want none", got)
	}
	// The next run sends it.
	r.fail = ""
	r.run(nil)
	r.expect(limitMemberID, near("$50.00"))
	r.expect(limitOtherID, near("$50.00"))
}
