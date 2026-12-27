//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/memory"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/notices"
	"github.com/upmo-ai/upmo/internal/platform/secretchain"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/workerkeys"
)

// dispatchPool is the pool gateway runs on in production: a real upmo_gateway
// login, which is neither the table owner nor BYPASSRLS.
func dispatchPool(t *testing.T, owner *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	return pgtest.Login(t, owner, "upmo_gateway")
}

const noticeManagerID = "22222222-2222-7222-8222-222222222222"

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// TestGatewayRoleGrants: with no upmo_ settings at all, upmo_gateway reads the
// house credential through gateway.credential_for_dispatch, the account and
// model, records a ledger row and a status,
// and may change nothing else. upmo_app still may not write the ledger.
func TestGatewayRoleGrants(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	var accountID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ('local', 'fake', 'house', 'local', true, 'everyone') RETURNING id::text`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.provider_models (account_id, model, position, listed) VALUES ($1::uuid, 'stub', 1, true)`, accountID); err != nil {
		t.Fatal(err)
	}
	sealed := []byte("sealed-house-key")
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce)
		VALUES ('house', $1, $2, 'k1', $3, $2)`, sealed, bytes.Repeat([]byte{7}, 12), []byte("wrapped-house-key")); err != nil {
		t.Fatal(err)
	}
	gw := dispatchPool(t, owner)
	store := postgres.Store{Pool: gw}

	var gotSealed []byte
	if err := gw.QueryRow(ctx, `
		SELECT ciphertext FROM gateway.credential_for_dispatch($1::uuid, 'house', 'fake', '', 'local', 'house', NULL, NULL)`, accountID).
		Scan(&gotSealed); err != nil || !bytes.Equal(gotSealed, sealed) {
		t.Fatalf("credential_for_dispatch(house) = %q %v", gotSealed, err)
	}
	if err := store.Record(ctx, domain.Entry{
		Route: "draft", LinkPosition: 1, AccountID: accountID, Model: "stub", PlanKind: "local",
		Class: domain.ClassOK, Principal: domain.Principal{Source: domain.SourceSystem},
	}); err != nil {
		t.Fatalf("ledger insert as upmo_gateway: %v", err)
	}
	// Settle reads hold_id; the unpriced-model notice filters and orders on
	// the rest. Nothing else on the ledger is readable to gateway.
	var tableSelect bool
	var ledgerCols string
	if err := owner.QueryRow(ctx, `
		SELECT EXISTS (
		         SELECT 1 FROM information_schema.table_privileges
		         WHERE grantee = 'upmo_gateway' AND table_schema = 'gateway'
		           AND table_name = 'ledger' AND privilege_type = 'SELECT'),
		       (SELECT string_agg(column_name, ',' ORDER BY column_name)
		        FROM information_schema.column_privileges
		        WHERE grantee = 'upmo_gateway' AND table_schema = 'gateway'
		          AND table_name = 'ledger' AND privilege_type = 'SELECT')`).Scan(&tableSelect, &ledgerCols); err != nil {
		t.Fatal(err)
	}
	if tableSelect || ledgerCols != "at,hold_id,id,model,price_source,provider_account_id,service_tier,unknown_notified_at" {
		t.Fatalf("upmo_gateway ledger SELECT: table=%t columns=%q", tableSelect, ledgerCols)
	}
	if _, err := gw.Exec(ctx, `SELECT cost_micro_usd FROM gateway.ledger`); sqlState(err) != "42501" {
		t.Fatalf("SELECT cost_micro_usd as upmo_gateway = %v, want 42501", err)
	}
	// Those columns are enough for the two statements: the settled-hold probe
	// and the unpriced-model notice, which marks the newest unknown row.
	var settled bool
	if err := gw.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM gateway.ledger WHERE hold_id = $1::uuid)`, uuid.NewString()).Scan(&settled); err != nil || settled {
		t.Fatalf("settled-hold probe as upmo_gateway = %t %v", settled, err)
	}
	if err := store.Record(ctx, domain.Entry{
		Route: "draft", LinkPosition: 1, AccountID: accountID, Model: "stub", PlanKind: "metered",
		Class: domain.ClassOK, Principal: domain.Principal{Source: domain.SourceSystem}, PriceSource: "unknown",
	}); err != nil {
		t.Fatalf("unknown-price ledger insert as upmo_gateway: %v", err)
	}
	var notified []string
	notifier := postgres.EstimateNotifier{
		Pool:             gw,
		SettingsManagers: func(context.Context) ([]string, error) { return []string{noticeManagerID}, nil },
		Notify: func(_ context.Context, _ pgx.Tx, userID, _ string) error {
			notified = append(notified, userID)
			return nil
		},
	}
	if err := notifier.NotifyEstimatedModel(ctx, domain.Account{ID: accountID}, "stub"); err != nil {
		t.Fatalf("NotifyEstimatedModel as upmo_gateway: %v", err)
	}
	var marked int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM gateway.ledger WHERE unknown_notified_at IS NOT NULL AND price_source = 'unknown'`).Scan(&marked); err != nil ||
		marked != 1 || len(notified) != 1 || notified[0] != noticeManagerID {
		t.Fatalf("notice marked %d rows, notified %v %v; want 1 row and [%s]", marked, notified, err, noticeManagerID)
	}
	if _, err := gw.Exec(ctx, `UPDATE gateway.provider_accounts SET name = 'x'`); sqlState(err) != "42501" {
		t.Fatalf("UPDATE name as upmo_gateway = %v, want 42501", err)
	}
	tag, err := gw.Exec(ctx, `UPDATE gateway.provider_accounts SET status = 'Connected', checked_at = now() WHERE credential_ref = 'house'`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("UPDATE status as upmo_gateway = %v %v", tag, err)
	}
	var gotAccount, gotModel string
	if err := gw.QueryRow(ctx, `
		SELECT a.id::text, m.model FROM gateway.provider_accounts AS a
		JOIN gateway.provider_models AS m ON m.account_id = a.id WHERE a.house`).Scan(&gotAccount, &gotModel); err != nil || gotAccount != accountID || gotModel != "stub" {
		t.Fatalf("house account and model = %q %q %v", gotAccount, gotModel, err)
	}
	rows, err := gw.Query(ctx, `SELECT identity.member_providers_allowed()`)
	if err != nil {
		t.Fatal(err)
	}
	fields := rows.FieldDescriptions()
	var allowed bool
	for rows.Next() {
		if err := rows.Scan(&allowed); err != nil {
			t.Fatal(err)
		}
	}
	rows.Close()
	if rows.Err() != nil || len(fields) != 1 || fields[0].Name != "member_providers_allowed" || !allowed {
		t.Fatalf("member_providers_allowed = %t fields %v %v", allowed, fields, rows.Err())
	}
	var serving, dispatching, bypass, create bool
	if err := gw.QueryRow(ctx, `
		SELECT gateway.serving(), gateway.dispatching(),
		       (SELECT rolbypassrls FROM pg_roles WHERE rolname = current_user),
		       has_schema_privilege(current_user, 'gateway', 'CREATE')`).Scan(&serving, &dispatching, &bypass, &create); err != nil ||
		serving || !dispatching || bypass || create {
		t.Fatalf("serving=%t dispatching=%t bypassrls=%t create=%t %v", serving, dispatching, bypass, create, err)
	}
	// Gateway reads no column of gateway.credentials: the payload comes only
	// through credential_for_dispatch, and only the worker unwraps.
	for _, stmt := range []string{
		`SELECT ref FROM gateway.credentials`,
		`SELECT ciphertext FROM gateway.credentials`,
		`SELECT wrapped_key FROM gateway.credentials`,
		`SELECT wrap_nonce FROM gateway.credentials`,
		`UPDATE gateway.credentials SET key_id = 'k2'`,
		`SELECT * FROM gateway.sandbox_credential_refs`,
		`SELECT email FROM identity.users`,
	} {
		if _, err := gw.Exec(ctx, stmt); sqlState(err) != "42501" {
			t.Errorf("upmo_gateway %q = %v, want 42501", stmt, err)
		}
	}
	// Only upmo_gateway may execute the dispatch read.
	const dispatchFn = `gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid)`
	var appExec, publicExec, gwExec bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', $1, 'EXECUTE'),
		       has_function_privilege('public', $1, 'EXECUTE'),
		       has_function_privilege('upmo_gateway', $1, 'EXECUTE')`, dispatchFn).Scan(&appExec, &publicExec, &gwExec); err != nil ||
		appExec || publicExec || !gwExec {
		t.Fatalf("EXECUTE on %s: upmo_app=%t public=%t upmo_gateway=%t %v", dispatchFn, appExec, publicExec, gwExec, err)
	}
	app := pgtest.AppLogin(t, owner)
	if _, err := app.Exec(ctx, `
		INSERT INTO gateway.ledger (route, link_position, model, plan_kind, failure_class, source)
		VALUES ('draft', 1, 'stub', 'local', 'ok', 'system')`); sqlState(err) != "42501" {
		t.Fatalf("ledger insert as upmo_app = %v, want 42501", err)
	}
}

// UPM-565 3.a: gateway observes state only; neither serving role can touch
// staging or start a reindex.
func TestGatewayReindexPrivileges(t *testing.T) {
	owner := pgtest.New(t)
	ctx := t.Context()
	for _, schema := range []struct {
		name string
		fs   fs.FS
	}{
		{gateway.Schema, gateway.Migrations()},
		{knowledge.Schema, knowledge.Migrations()},
		{memory.Schema, memory.Migrations()},
	} {
		if err := migrate.Up(ctx, owner, schema.name, schema.fs); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"upmo_gateway", "upmo_runner"} {
		var stateSelect, stateWrite, chunks, facts, start, size bool
		if err := owner.QueryRow(ctx, `
			SELECT has_table_privilege($1, 'gateway.embedding_reindex', 'SELECT'),
			       has_table_privilege($1, 'gateway.embedding_reindex', 'INSERT, UPDATE, DELETE'),
			       has_table_privilege($1, 'knowledge.chunk_vectors_next', 'SELECT, INSERT, UPDATE, DELETE'),
			       has_table_privilege($1, 'memory.fact_vectors_next', 'SELECT, INSERT, UPDATE, DELETE'),
			       has_function_privilege($1, 'gateway.start_embedding_reindex(uuid, text)', 'EXECUTE'),
			       has_function_privilege($1, 'gateway.embedding_reindex_size()', 'EXECUTE')`, role).
			Scan(&stateSelect, &stateWrite, &chunks, &facts, &start, &size); err != nil {
			t.Fatal(err)
		}
		if stateWrite || chunks || facts || start || size || stateSelect != (role == "upmo_gateway") {
			t.Fatalf("%s reindex privileges: state select=%t write=%t chunks=%t facts=%t start=%t size=%t", role, stateSelect, stateWrite, chunks, facts, start, size)
		}
	}
}

// Invariant 5: the key read fails closed, and only the function's own
// marked refusal is a refusal; any other error is a missing key.
func TestGatewayDispatchKeyRefusalsAreMarked(t *testing.T) {
	t.Setenv("UPMO_CREDENTIAL_t5_house", "sk-t5-house")
	owner := pgtest.New(t)
	ctx := t.Context()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ('t5', 'fake', 't5_house', 'local', true, 'everyone') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	reader := gateway.DispatchKeys{Pool: dispatchPool(t, owner), Env: secretchain.EnvSecrets{}}
	link := domain.Link{Account: domain.Account{ID: id, CredentialRef: "t5_house", Adapter: "fake", PlanKind: "local"}}
	read := func(k gateway.DispatchKeys, link domain.Link) (gatewayapp.Key, error) {
		return k.Read(ctx, gatewayapp.KeyRequest{Mode: gatewayapp.KeyHouse, Link: link})
	}

	if got, err := read(reader, link); err != nil || got.Secret != "sk-t5-house" || got.ViaTeam != "" {
		t.Fatalf("allowed read = %+v %v", got, err)
	}
	wrongRef := link
	wrongRef.Account.CredentialRef = "t5_other"
	if _, err := read(reader, wrongRef); !errors.Is(err, gatewayapp.ErrKeyRefused) {
		t.Fatalf("wrong ref = %v, want ErrKeyRefused", err)
	}
	// The id check runs before the pool check: no pool, still a refusal.
	badID := link
	badID.Account.ID = "not-a-uuid"
	if _, err := read(gateway.DispatchKeys{}, badID); !errors.Is(err, gatewayapp.ErrKeyRefused) {
		t.Fatalf("account not-a-uuid with no pool = %v, want ErrKeyRefused", err)
	}
	const call = `SELECT * FROM gateway.credential_for_dispatch($1::uuid, 't5_house', 'fake', '', 'local', 'house', NULL, NULL)`
	var pgErr *pgconn.PgError
	if _, err := owner.Exec(ctx, call, id); !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.ConstraintName != "credential_for_dispatch" {
		t.Fatalf("owner call = %v, want 42501 marked credential_for_dispatch", err)
	}
	pgErr = nil
	if _, err := pgtest.AppLogin(t, owner).Exec(ctx, call, id); !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.ConstraintName != "" {
		t.Fatalf("upmo_app call = %v, want an unmarked 42501", err)
	}
	if _, err := owner.Exec(ctx, `REVOKE EXECUTE ON FUNCTION gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid) FROM upmo_gateway`); err != nil {
		t.Fatal(err)
	}
	if _, err := read(reader, link); !errors.Is(err, gateway.ErrMissing) || errors.Is(err, gatewayapp.ErrKeyRefused) {
		t.Fatalf("read with EXECUTE revoked = %v, want ErrMissing", err)
	}
}

// Invariant 11: the gateway refuses to start on a schema that still lets it
// read credentials or does not let it run the dispatch read.
func TestGatewayRefusesToStartOnAStaleSchema(t *testing.T) {
	owner := pgtest.New(t)
	ctx := t.Context()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	gw := dispatchPool(t, owner)
	if err := gateway.CheckDispatchKeys(ctx, gw); err != nil {
		t.Fatalf("fresh schema = %v, want nil", err)
	}
	if err := gateway.CheckDispatchKeys(ctx, nil); err == nil {
		t.Fatal("no pool = nil, want an error")
	}
	exec := func(stmt string) {
		t.Helper()
		if _, err := owner.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(`GRANT SELECT (ref) ON gateway.credentials TO upmo_gateway`)
	if err := gateway.CheckDispatchKeys(ctx, gw); err == nil {
		t.Fatal("credentials SELECT granted = nil, want an error")
	}
	exec(`REVOKE SELECT (ref) ON gateway.credentials FROM upmo_gateway`)
	exec(`REVOKE EXECUTE ON FUNCTION gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid) FROM upmo_gateway`)
	if err := gateway.CheckDispatchKeys(ctx, gw); err == nil || err.Error() != "gateway: the database schema is older than this gateway; rebuild the database" {
		t.Fatalf("EXECUTE revoked = %v, want the stale-schema error", err)
	}
}

// identity.teams_of returns a person's team ids and nothing about anyone.
func TestTeamsOfReturnsTeamIDsOnly(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	var person, team string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('ada@example.com', sha256('ada@example.com'::bytea), 'k1', 'Ada', (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		RETURNING id::text`).Scan(&person); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ('Team T') RETURNING id::text`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, team, person); err != nil {
		t.Fatal(err)
	}
	gw := dispatchPool(t, owner)
	rows, err := gw.Query(ctx, `SELECT identity.teams_of($1::uuid)::text[]`, person)
	if err != nil {
		t.Fatal(err)
	}
	fields := rows.FieldDescriptions()
	var teams []string
	for rows.Next() {
		if err := rows.Scan(&teams); err != nil {
			t.Fatal(err)
		}
	}
	rows.Close()
	if len(fields) != 1 || fields[0].Name == "email" || len(teams) != 1 || teams[0] != team {
		t.Fatalf("teams_of = %v fields %v, want [%s]", teams, fields, team)
	}
	if got, err := (postgres.Store{Pool: gw}).TeamsOf(ctx, person); err != nil || len(got) != 1 || got[0] != team {
		t.Fatalf("Store.TeamsOf = %v %v", got, err)
	}
	if _, err := gw.Exec(ctx, `SELECT * FROM identity.team_members`); sqlState(err) != "42501" {
		t.Fatalf("upmo_gateway SELECT team_members = %v, want 42501", err)
	}
}

func chatAccountsOwner(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	owner := pgtest.New(t)
	if err := migrate.Up(t.Context(), owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	chatAccountsPerson(t, owner, "founder", "owner")
	return owner, chatAccountsPerson(t, owner, "alice", "member")
}

func chatAccountsPerson(t *testing.T, owner *pgxpool.Pool, name, role string) string {
	t.Helper()
	var id string
	if err := owner.QueryRow(t.Context(), `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
		RETURNING id::text`, name+"@example.com", name, role).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

type chatAccountRow struct {
	name, user, visibility, status string
	teams                          []string
	disabled, retired              bool
}

func addChatAccount(t *testing.T, owner *pgxpool.Pool, row chatAccountRow) string {
	t.Helper()
	var id string
	if err := owner.QueryRow(t.Context(), `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, adapter, credential_ref, plan_kind, house, status, enabled)
		VALUES (NULLIF($1, '')::uuid, $2, COALESCE($3::uuid[], '{}'), $4, 'fake', $4, 'subscription', $1 = '', $5, $6)
		RETURNING id::text`, row.user, row.visibility, row.teams, row.name, row.status, !row.disabled).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(t.Context(), `
		INSERT INTO gateway.provider_models (account_id, model, position, retired)
		VALUES ($1::uuid, 'm-chat', 1, $2)`, id, row.retired); err != nil {
		t.Fatal(err)
	}
	return id
}

func chatAccountIDs(accounts []domain.Provider) []string {
	ids := make([]string, 0, len(accounts))
	for _, p := range accounts {
		ids = append(ids, p.ID)
	}
	return ids
}

func TestChatAccountsListsOnlyWhatThePersonMayUse(t *testing.T) {
	owner, person := chatAccountsOwner(t)
	other := chatAccountsPerson(t, owner, "bob", "member")
	var teams []string
	for _, name := range []string{"Team A", "Team B"} {
		var id string
		if err := owner.QueryRow(t.Context(), `INSERT INTO identity.teams (name) VALUES ($1) RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		teams = append(teams, id)
	}
	if _, err := owner.Exec(t.Context(), `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, teams[0], person); err != nil {
		t.Fatal(err)
	}
	own := addChatAccount(t, owner, chatAccountRow{name: "zz-own", user: person, visibility: "private", status: domain.StatusConnected})
	team := addChatAccount(t, owner, chatAccountRow{name: "yy-team", user: other, visibility: "team", status: domain.StatusRateLimited, teams: teams[:1]})
	everyone := addChatAccount(t, owner, chatAccountRow{name: "bb-everyone", user: other, visibility: "everyone", status: domain.StatusOffline})
	house := addChatAccount(t, owner, chatAccountRow{name: "aa-house", visibility: "everyone", status: domain.StatusConnected})
	for _, row := range []chatAccountRow{
		{name: "team-b", user: other, visibility: "team", status: domain.StatusConnected, teams: teams[1:]},
		{name: "other-private", user: other, visibility: "private", status: domain.StatusConnected},
		{name: "disabled", user: person, visibility: "private", status: domain.StatusConnected, disabled: true},
		{name: "not-connected", user: person, visibility: "private", status: domain.StatusNotConnected},
		{name: "key-rejected", user: person, visibility: "private", status: domain.StatusKeyRejected},
		{name: "retired-only", user: person, visibility: "private", status: domain.StatusConnected, retired: true},
	} {
		addChatAccount(t, owner, row)
	}

	store := postgres.Store{Pool: dispatchPool(t, owner)}
	check := func(teamIDs, want []string) {
		t.Helper()
		got, err := store.ChatAccounts(t.Context(), person, teamIDs)
		if ids := chatAccountIDs(got); err != nil || !slices.Equal(ids, want) {
			t.Fatalf("teams=%v got=%v want=%v err=%v", teamIDs, ids, want, err)
		}
	}
	check(teams[:1], []string{own, team, everyone, house})
	check(nil, []string{own, everyone, house})
	check([]string{}, []string{own, everyone, house})
	if _, err := owner.Exec(t.Context(), `UPDATE identity.workspace SET allow_member_providers = false`); err != nil {
		t.Fatal(err)
	}
	check(teams[:1], []string{team, everyone, house})
	if got, err := store.ChatAccounts(t.Context(), "u", nil); got != nil || err != nil {
		t.Fatalf("invalid user: got=%v err=%v", got, err)
	}
}

func TestChatAccountsHoldsOneConnection(t *testing.T) {
	owner, person := chatAccountsOwner(t)
	id := addChatAccount(t, owner, chatAccountRow{name: "own", user: person, visibility: "private", status: domain.StatusConnected})
	many := postgres.Store{Pool: dispatchPool(t, owner)}
	want, err := many.ChatAccounts(t.Context(), person, nil)
	if err != nil || !slices.Equal(chatAccountIDs(want), []string{id}) {
		t.Fatalf("four-connection pool: got=%v err=%v", want, err)
	}
	cfg, err := pgxpool.ParseConfig(pgtest.LoginURL(t, owner, "upmo_gateway"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := (postgres.Store{Pool: one}).ChatAccounts(ctx, person, nil)
	if err != nil || !slices.Equal(chatAccountIDs(got), chatAccountIDs(want)) {
		t.Fatalf("one-connection pool: got=%v err=%v", got, err)
	}
}

func TestChatAccountsKnowsAnEmbeddingModelFromTheCatalog(t *testing.T) {
	owner, person := chatAccountsOwner(t)
	id := addChatAccount(t, owner, chatAccountRow{name: "own", user: person, visibility: "private", status: domain.StatusConnected})
	if _, err := owner.Exec(t.Context(), `
		INSERT INTO gateway.provider_models (account_id, model, position)
		VALUES ($1::uuid, 'upm474-embed', 2)`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(t.Context(), `
		INSERT INTO gateway.prices (vendor, model, version, kind)
		VALUES ('', 'upm474-embed', 'v1', 'embedding')`); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: dispatchPool(t, owner)}
	got, err := store.ChatAccounts(t.Context(), person, nil)
	if err != nil || len(got) != 1 || got[0].ID != id || got[0].ModelKinds["upm474-embed"] != domain.KindEmbedding {
		t.Fatalf("accounts=%+v err=%v", got, err)
	}
	links := domain.ImplicitChatRoute("chat", got).Links
	if len(links) != 1 || links[0].Model != "m-chat" {
		t.Fatalf("links=%+v", links)
	}
}

// The unpriced-model notice goes only to a settings manager, through the
// definer that is the gateway role's one notice write.
func TestGatewayNoticeOnlyForSettingsManagers(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := notices.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var manager, member string
	for _, p := range []struct {
		into        *string
		email, role string
	}{{&manager, "owner@example.com", "owner"}, {&member, "member@example.com", "member"}} {
		if err := owner.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($2, 'UTF8')), 'k1', 'P', (SELECT id FROM identity.roles WHERE key = $3), now())
			RETURNING id::text`, p.email, p.email, p.role).Scan(p.into); err != nil {
			t.Fatal(err)
		}
	}
	gw := dispatchPool(t, owner)
	managers, err := gateway.SchemaVersions(ctx, gw)
	if err != nil || managers["gateway"] != 1 || managers["identity"] != 1 {
		t.Fatalf("schema versions as upmo_gateway = %v %v", managers, err)
	}
	insert := func(id string) error {
		tx, err := gw.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		uid, err := uuid.Parse(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := notices.InsertForManagerTx(ctx, tx, uid, notices.KindFailed, "Provider local: model m price is unknown"); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := insert(manager); err != nil {
		t.Fatalf("notice for a settings manager: %v", err)
	}
	if err := insert(member); sqlState(err) != "42501" {
		t.Fatalf("notice for a member = %v, want 42501", err)
	}
	var n int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM notices.notifications`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("notifications = %d %v, want 1", n, err)
	}
	if _, err := gw.Exec(ctx, `SELECT * FROM notices.notifications`); sqlState(err) != "42501" {
		t.Fatalf("upmo_gateway SELECT notifications = %v, want 42501", err)
	}
}

func gatewayEnv(t *testing.T, dbURL string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_DATABASE_GATEWAY_URL", dbURL)
	t.Setenv("UPMO_PUBLIC_URL", "http://127.0.0.1:8082")
	t.Setenv("UPMO_LISTEN_ADDR", addr)
	t.Setenv("UPMO_GATEWAY_KEY", mustMaster(t))
	// A worker nobody listens on: a test that gets past the pool checks
	// starts a real one and points these at it.
	t.Setenv("UPMO_WORKER_URL", "http://127.0.0.1:1")
	t.Setenv("UPMO_WORKER_GATEWAY_KEY", svcsig.KeyPrefix+"worker-gateway_"+base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'w'}, 32)))
	return addr
}

func ownerURL(t *testing.T, owner *pgxpool.Pool) string {
	t.Helper()
	u, err := url.Parse(owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + owner.Config().ConnConfig.Database
	return u.String()
}

// Gateway refuses the owner URL: a superuser would ignore every policy.
func TestGatewayStartupRefusesOwnerURL(t *testing.T) {
	owner := pgtest.New(t)
	if err := migrate.Up(context.Background(), owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	gatewayEnv(t, ownerURL(t, owner))
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") || !strings.Contains(err.Error(), "UPMO_DATABASE_GATEWAY_URL") {
			t.Fatalf("run with the owner URL = %v, want a refusal naming BYPASSRLS", err)
		}
	case <-time.After(20 * time.Second):
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-done
		t.Fatal("gateway started on the owner URL")
	}
}

// Gateway starts as upmo_gateway, which has no CREATE on schema gateway, and
// serves /readyz: it runs no migration of its own.
func TestGatewayStartsAsUpmoGatewayWithoutMigrating(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	var create bool
	if err := owner.QueryRow(ctx, `SELECT has_schema_privilege('upmo_gateway', 'gateway', 'CREATE')`).Scan(&create); err != nil || create {
		t.Fatalf("upmo_gateway CREATE on gateway = %t %v", create, err)
	}
	addr := gatewayEnv(t, pgtest.LoginURL(t, owner, "upmo_gateway"))
	// The real entry point checks the worker, signed, before it serves.
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		if name == gateway.EnvMasterKey {
			return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'1'}, 32)), true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	worker := workerkeys.Start(t, owner, ring)
	t.Setenv("UPMO_WORKER_URL", worker.URL)
	t.Setenv("UPMO_WORKER_GATEWAY_KEY", worker.Key[svcsig.AudienceWorkerGateway])
	done := make(chan error, 1)
	go func() { done <- run() }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("gateway stopped: %v", err)
		default:
		}
		resp, err := http.Get("http://" + addr + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway never served /readyz: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// run stops on SIGTERM, which its own signal context catches.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("gateway shutdown: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("gateway did not stop on SIGTERM")
	}
}

// UPM-338 4.a and 4.b: key mode workspace reads only the workspace's
// embedding account, while it is enabled, house or shared with everyone, and
// its model is not retired there.
func TestWorkspaceKeyMode(t *testing.T) {
	t.Setenv("UPMO_CREDENTIAL_k_house", "sk-house")
	owner, person := chatAccountsOwner(t)
	ctx := t.Context()
	var house, everyone string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ('house', 'fake', 'k_house', 'local', true, 'everyone') RETURNING id::text`).Scan(&house); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ($1::uuid, 'shared', 'fake', 'k_shared', 'local', false, 'everyone') RETURNING id::text`, person).Scan(&everyone); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.provider_models (account_id, model, position)
		VALUES ($1::uuid, 'm1', 1), ($2::uuid, 'm1', 1)`, house, everyone); err != nil {
		t.Fatal(err)
	}
	gw := dispatchPool(t, owner)
	refs := map[string]string{house: "k_house", everyone: "k_shared"}
	read := func(account string) error {
		_, err := gw.Exec(ctx, `
			SELECT * FROM gateway.credential_for_dispatch($1::uuid, $2, 'fake', '', 'local', 'workspace', NULL, NULL)`,
			account, refs[account])
		return err
	}
	refused := func(label, account string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if err := read(account); !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.ConstraintName != "credential_for_dispatch" {
			t.Fatalf("%s = %v, want 42501 marked credential_for_dispatch", label, err)
		}
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}

	pgtest.SetEmbeddingModel(t, owner, house, "m1")
	if err := read(house); err != nil {
		t.Fatalf("the setting's house account = %v, want a row", err)
	}
	key, err := gateway.DispatchKeys{Pool: gw, Env: secretchain.EnvSecrets{}}.Read(ctx, gatewayapp.KeyRequest{
		Mode: gatewayapp.KeyWorkspace,
		Link: domain.Link{Model: "m1", Account: domain.Account{ID: house, CredentialRef: "k_house", Adapter: "fake", PlanKind: "local"}},
	})
	if err != nil || key.Secret != "sk-house" || key.Visibility != "everyone" {
		t.Fatalf("DispatchKeys workspace read = %+v %v, want sk-house everyone", key, err)
	}
	refused("an everyone account that is not the setting", everyone)

	pgtest.SetEmbeddingModel(t, owner, everyone, "m1")
	if err := read(everyone); err != nil {
		t.Fatalf("the setting's everyone account = %v, want a row", err)
	}
	refused("the house account once it is not the setting", house)
	exec(`UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, everyone)
	refused("the setting's account made private", everyone)
	exec(`UPDATE gateway.provider_accounts SET visibility = 'everyone', enabled = false WHERE id = $1::uuid`, everyone)
	refused("the setting's account disabled", everyone)

	pgtest.SetEmbeddingModel(t, owner, house, "m1")
	exec(`UPDATE gateway.provider_models SET retired = true WHERE account_id = $1::uuid AND model = 'm1'`, house)
	refused("the setting's house account with m1 retired", house)
	pgtest.SetEmbeddingModel(t, owner, "", "")
	exec(`UPDATE gateway.provider_models SET retired = false WHERE account_id = $1::uuid`, house)
	refused("no setting", house)
}

// UPM-485 4.a: gateway.dispatch_may_open is the owner's alone. No service
// role may call it, gateway's included; the owner gets its answer.
func TestGatewayRoleCannotCallDispatchMayOpen(t *testing.T) {
	owner := pgtest.New(t)
	ctx := t.Context()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ('may', 'fake', 'may_house', 'local', true, 'everyone') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	const call = `SELECT gateway.dispatch_may_open($1::uuid, 'may_house', 'fake', '', 'local', 'house', NULL, NULL)`
	var open bool
	if err := owner.QueryRow(ctx, call, id).Scan(&open); err != nil || !open {
		t.Fatalf("owner call = %t %v, want true", open, err)
	}
	for _, role := range []string{"upmo_gateway", "upmo_app", "upmo_sandbox", "upmo_runner"} {
		if _, err := pgtest.Login(t, owner, role).Exec(ctx, call, id); sqlState(err) != "42501" {
			t.Errorf("%s call = %v, want 42501", role, err)
		}
		var may bool
		if err := owner.QueryRow(ctx, `
			SELECT has_function_privilege($1, 'gateway.dispatch_may_open(uuid, text, text, text, text, text, uuid, uuid)', 'EXECUTE')`, role).Scan(&may); err != nil || may {
			t.Errorf("%s may execute gateway.dispatch_may_open = %t %v", role, may, err)
		}
	}
}

// UPM-485 4.b: the gateway migration's Down drops gateway.dispatch_may_open.
func TestGatewayMigrationDownDropsDispatchMayOpen(t *testing.T) {
	owner := pgtest.New(t)
	ctx := t.Context()
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		t.Helper()
		var n int
		if err := owner.QueryRow(ctx, `
			SELECT count(*) FROM pg_proc AS p JOIN pg_namespace AS n ON n.oid = p.pronamespace
			WHERE n.nspname = 'gateway' AND p.proname = 'dispatch_may_open'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("gateway.dispatch_may_open after Up = %d, want 1", n)
	}
	raw, err := fs.ReadFile(gateway.Migrations(), "00001_gateway.sql")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "-- +goose Down"
	_, down, ok := strings.Cut(string(raw), marker)
	if !ok {
		t.Fatalf("missing %q in 00001_gateway.sql", marker)
	}
	if _, err := owner.Exec(ctx, down); err != nil {
		t.Fatalf("exec goose Down SQL: %v", err)
	}
	if n := count(); n != 0 {
		t.Fatalf("gateway.dispatch_may_open after Down = %d, want 0", n)
	}
}
