//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/config"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/sealer"
)

// The link-issued events name the event alone: who got the link is already in
// the audit trail, and the log must not carry the address.
func TestLinkIssuedLogsCarryNoEmailAddress(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	for schema, files := range map[string]fs.FS{audit.Schema: audit.Migrations(), identity.Schema: identity.Migrations()} {
		if err := migrate.Up(ctx, owner, schema, files); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := identity.Sessions(owner, identity.IdleTimeout, identity.MaxAge)
	passkeys, err := identity.Passkeys(owner, sealer.NewEmail(t), sessions, "http://localhost:5173", "localhost", log)
	if err != nil {
		t.Fatal(err)
	}
	members := identity.Members(owner, sealer.NewEmail(t), "http://localhost:5173", brainops.LinkMail(config.EnvProduction, config.SMTP{}), log)

	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if err := bootstrap(ctx, passkeys, []string{"--email", "founder@example.com", "--name", "Founder"}); err != nil {
		t.Fatal(err)
	}
	if err := recover(ctx, passkeys, members, []string{"--email", "founder@example.com"}); err != nil {
		t.Fatal(err)
	}

	out := logs.String()
	if !strings.Contains(out, "bootstrap link issued") || !strings.Contains(out, "recover link issued") {
		t.Fatalf("log = %s, want both link-issued events", out)
	}
	if strings.Contains(out, "founder@example.com") {
		t.Fatalf("log = %s, want no address", out)
	}
}

func TestMigrateCommandAppliesAllSchemasAndAgents(t *testing.T) {
	t.Setenv("UPMO_ENV", "development")
	owner := pgtest.New(t)
	u, err := url.Parse(owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + owner.Config().ConnConfig.Database
	t.Setenv("UPMO_DATABASE_URL", u.String())
	if err := command("migrate", nil); err != nil {
		t.Fatalf("command(migrate) = %v", err)
	}
	ctx := context.Background()
	supported, err := brainops.SupportedSchemaVersions()
	if err != nil {
		t.Fatalf("SupportedSchemaVersions: %v", err)
	}
	wantSchemas := []string{
		"audit", "identity", "memory", "knowledge", "tasks", "chat",
		"decisions", "artifacts", "runtime", "gateway", "notices", "platform", "agents",
	}
	if len(supported) != len(wantSchemas) {
		t.Fatalf("SupportedSchemaVersions count = %d, want %d: %v", len(supported), len(wantSchemas), supported)
	}
	for _, s := range wantSchemas {
		if supported[s] != 1 {
			t.Fatalf("supported[%s] = %d, want 1", s, supported[s])
		}
	}

	versions, err := migrate.SchemaVersions(ctx, owner)
	if err != nil {
		t.Fatalf("SchemaVersions: %v", err)
	}
	if len(versions) != len(wantSchemas) {
		t.Fatalf("applied schemas = %d, want %d: %v", len(versions), len(wantSchemas), versions)
	}
	for _, s := range wantSchemas {
		if versions[s] != 1 {
			t.Fatalf("applied schema[%s] = %d, want 1", s, versions[s])
		}
	}

	if err := audit.Migrated(ctx, owner); err != nil {
		t.Fatalf("audit.Migrated: %v", err)
	}
	var migratedChanges string
	if err := owner.QueryRow(ctx, `SELECT changes::text FROM audit.pending WHERE action = 'system.migrated'`).Scan(&migratedChanges); err != nil {
		t.Fatalf("read audit.pending system.migrated: %v", err)
	}
	var gotChanges audit.Changes
	if err := json.Unmarshal([]byte(migratedChanges), &gotChanges); err != nil {
		t.Fatalf("unmarshal system.migrated changes: %v", err)
	}
	const wantMigratedVersions = "agents=1 artifacts=1 audit=1 chat=1 decisions=1 gateway=1 identity=1 knowledge=1 memory=1 notices=1 platform=1 runtime=1 tasks=1"
	if got := gotChanges.Values["versions"].To; got != wantMigratedVersions {
		t.Fatalf("system.migrated versions = %v, want %q", got, wantMigratedVersions)
	}

	for _, obj := range []string{
		"gateway.agent_bundles",
		"gateway.task_tokens",
		"identity.principals",
		"chat.agents",
		"memory.lessons",
		"runtime.seats",
		"gateway.provider_account_teams",
	} {
		var reg *string
		if err := owner.QueryRow(ctx, `SELECT to_regclass($1)::text`, obj).Scan(&reg); err != nil {
			t.Fatal(err)
		}
		if reg != nil {
			t.Fatalf("%s still exists after migrate", obj)
		}
	}
	var alertProc *string
	if err := owner.QueryRow(ctx, `SELECT to_regprocedure('gateway.cache_hit_alert(integer, integer)')::text`).Scan(&alertProc); err != nil {
		t.Fatal(err)
	}
	if alertProc != nil {
		t.Fatalf("gateway.cache_hit_alert still exists: %q", *alertProc)
	}
	for _, present := range []string{"runtime.task_sandboxes", "agents.lessons", "agents.agents", "tasks.run_history"} {
		var reg *string
		if err := owner.QueryRow(ctx, `SELECT to_regclass($1)::text`, present).Scan(&reg); err != nil {
			t.Fatal(err)
		}
		if reg == nil {
			t.Fatalf("%s was not created by migrate", present)
		}
	}
	var msgSeqCols int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'tasks' AND table_name = 'runs'
		  AND column_name = 'msg_seq' AND data_type = 'integer'`).Scan(&msgSeqCols); err != nil {
		t.Fatal(err)
	}
	if msgSeqCols != 1 {
		t.Fatalf("tasks.runs integer msg_seq columns = %d, want 1", msgSeqCols)
	}
	var appRunsTableInsert, appRunsMsgSeqInsert, appRunsStateInsert bool
	if err := owner.QueryRow(ctx, `
		SELECT has_table_privilege('upmo_app', 'tasks.runs', 'INSERT'),
		       has_column_privilege('upmo_app', 'tasks.runs', 'msg_seq', 'INSERT'),
		       has_column_privilege('upmo_app', 'tasks.runs', 'state', 'INSERT')`).Scan(
		&appRunsTableInsert, &appRunsMsgSeqInsert, &appRunsStateInsert,
	); err != nil {
		t.Fatal(err)
	}
	if appRunsTableInsert || appRunsMsgSeqInsert || !appRunsStateInsert {
		t.Fatalf("upmo_app tasks.runs INSERT privs table=%t msg_seq=%t state=%t, want false/false/true",
			appRunsTableInsert, appRunsMsgSeqInsert, appRunsStateInsert)
	}
	var runnerMsgSeqUpdate, runnerHistorySelect, runnerHistoryInsert, runnerHistoryUpdate bool
	if err := owner.QueryRow(ctx, `
		SELECT has_column_privilege('upmo_runner', 'tasks.runs', 'msg_seq', 'UPDATE'),
		       has_table_privilege('upmo_runner', 'tasks.run_history', 'SELECT'),
		       has_table_privilege('upmo_runner', 'tasks.run_history', 'INSERT'),
		       has_column_privilege('upmo_runner', 'tasks.run_history', 'history', 'UPDATE')`).Scan(
		&runnerMsgSeqUpdate, &runnerHistorySelect, &runnerHistoryInsert, &runnerHistoryUpdate,
	); err != nil {
		t.Fatal(err)
	}
	if !runnerMsgSeqUpdate || !runnerHistorySelect || !runnerHistoryInsert || !runnerHistoryUpdate {
		t.Fatalf("upmo_runner evidence privs msg_seq_upd=%t hist_sel=%t hist_ins=%t hist_upd=%t, want all true",
			runnerMsgSeqUpdate, runnerHistorySelect, runnerHistoryInsert, runnerHistoryUpdate)
	}
	var lessonCol int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'memory' AND table_name = 'facts' AND column_name = 'lesson'`).Scan(&lessonCol); err != nil {
		t.Fatal(err)
	}
	if lessonCol != 0 {
		t.Fatal("memory.facts still has lesson column")
	}
	var budgetCols int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'tasks' AND table_name = 'tasks'
		  AND column_name IN ('budget', 'held', 'spent')
		  AND data_type = 'bigint'`).Scan(&budgetCols); err != nil {
		t.Fatal(err)
	}
	if budgetCols != 3 {
		t.Fatalf("tasks.tasks bigint budget columns = %d, want 3", budgetCols)
	}
	var microCols int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'tasks' AND table_name = 'tasks'
		  AND column_name IN ('budget_micro_usd', 'held_micro_usd', 'spent_micro_usd')`).Scan(&microCols); err != nil {
		t.Fatal(err)
	}
	if microCols != 0 {
		t.Fatalf("tasks.tasks duplicate micro-USD columns = %d, want 0", microCols)
	}
	var tplBudgetCols int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'tasks' AND table_name = 'templates'
		  AND column_name = 'budget' AND data_type = 'bigint'`).Scan(&tplBudgetCols); err != nil {
		t.Fatal(err)
	}
	if tplBudgetCols != 1 {
		t.Fatalf("tasks.templates bigint budget columns = %d, want 1", tplBudgetCols)
	}

	var isSuper, bypassRLS bool
	if err := owner.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'upmo_app'`).Scan(&isSuper, &bypassRLS); err != nil {
		t.Fatal(err)
	}
	if isSuper || bypassRLS {
		t.Fatalf("upmo_app flags super=%v bypassrls=%v, want false/false", isSuper, bypassRLS)
	}
	var ownedTables int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM pg_tables
		WHERE tableowner = 'upmo_app' AND schemaname = ANY($1)`, wantSchemas).Scan(&ownedTables); err != nil {
		t.Fatal(err)
	}
	if ownedTables != 0 {
		t.Fatalf("upmo_app owns %d app tables, want 0", ownedTables)
	}

	wantPrivs := map[string]rolePrivs{
		"agents.agents": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"check_criteria", "connector_ids", "created_at", "default_model_id", "default_model_provider", "default_route", "description", "enabled", "id", "installed", "instructions", "knowledge_folder_ids", "name", "owner_user_id", "pack_version", "plan_approval", "role", "slug", "team_ids", "tool_classes", "updated_at", "version", "visibility"},
			Insert: []string{"check_criteria", "connector_ids", "created_at", "default_model_id", "default_model_provider", "default_route", "description", "enabled", "id", "installed", "instructions", "knowledge_folder_ids", "name", "owner_user_id", "pack_version", "plan_approval", "role", "slug", "team_ids", "tool_classes", "updated_at", "version", "visibility"},
			Update: []string{"check_criteria", "connector_ids", "default_model_id", "default_model_provider", "default_route", "description", "enabled", "instructions", "knowledge_folder_ids", "name", "plan_approval", "role", "slug", "team_ids", "tool_classes", "updated_at", "version", "visibility"},
		},
		"agents.goose_checksums":  {},
		"agents.goose_db_version": {},
		"agents.lessons": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"agent_id", "always_inline", "body", "cue", "id", "title", "updated_at"},
			Insert: []string{"agent_id", "always_inline", "body", "cue", "id", "title", "updated_at"},
			Update: []string{"always_inline", "body", "cue", "title", "updated_at"},
		},
		"agents.versions": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"agent_id", "created_at", "created_by", "digest", "snapshot", "version"},
			Insert: []string{"agent_id", "created_at", "created_by", "digest", "snapshot", "version"},
		},
		"artifacts.artifacts": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"created_at", "id", "kind", "mime", "name", "object_key", "object_type", "owner_user_id", "size_bytes", "store", "task_id", "visibility", "visibility_team_id"},
			Insert: []string{"created_at", "id", "kind", "mime", "name", "object_key", "object_type", "owner_user_id", "size_bytes", "store", "task_id", "visibility", "visibility_team_id"},
		},
		"artifacts.goose_checksums":  {},
		"artifacts.goose_db_version": {},
		"audit.anchors":              {},
		"audit.events": {
			Table:  []string{"SELECT"},
			Select: []string{"action", "actor_id", "actor_role_id", "actor_type", "changes", "credential_id", "credential_type", "hash", "id", "occurred_at", "outcome", "position", "prev_hash", "reason", "request_id", "sealed_at", "service", "source_ip", "target_id", "target_type", "user_agent"},
		},
		"audit.events_default":   {},
		"audit.events_y2026m11":  {},
		"audit.events_y2026m12":  {},
		"audit.events_y2027m01":  {},
		"audit.goose_checksums":  {},
		"audit.goose_db_version": {},
		"audit.head":             {},
		"audit.pending": {
			Table:  []string{"INSERT"},
			Insert: []string{"action", "actor_id", "actor_role_id", "actor_type", "changes", "credential_id", "credential_type", "id", "occurred_at", "outcome", "reason", "request_id", "service", "source_ip", "target_id", "target_type", "user_agent"},
		},
		"audit.push_cursor": {},
		"chat.action_logs": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"action", "args_digest", "call_id", "chat_id", "completed_at", "dry_run", "error_text", "executed_at", "line_id", "preview", "response_digest", "scope_id", "state", "tool_name", "untrusted_origin", "user_id", "user_line_id"},
			Insert: []string{"action", "args_digest", "call_id", "chat_id", "completed_at", "dry_run", "error_text", "executed_at", "line_id", "preview", "response_digest", "scope_id", "state", "tool_name", "untrusted_origin", "user_id", "user_line_id"},
			Update: []string{"completed_at", "error_text", "response_digest", "state"},
		},
		"chat.chats": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"created_at", "id", "object_type", "owner_user_id", "private_read", "rolling_summary", "summary_up_to_line_id", "summary_up_to_seq", "tainted", "title", "visibility", "visibility_team_id"},
			Insert: []string{"created_at", "id", "object_type", "owner_user_id", "private_read", "rolling_summary", "summary_up_to_line_id", "summary_up_to_seq", "tainted", "title", "visibility", "visibility_team_id"},
			Update: []string{"id", "object_type", "title", "visibility", "visibility_team_id"},
		},
		"chat.defaults": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"account_id", "model_id", "role", "route_id", "user_id"},
			Insert: []string{"account_id", "model_id", "role", "route_id", "user_id"},
			Update: []string{"account_id", "model_id", "route_id"},
		},
		"chat.deltas": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"at", "body", "chat_id", "id", "kind", "line_id", "seq"},
			Insert: []string{"at", "body", "chat_id", "id", "kind", "line_id", "seq"},
		},
		"chat.findings": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"author_id", "body", "chat_id", "created_at", "id", "kind", "line_id", "private_read", "source_ref", "title", "untrusted"},
			Insert: []string{"author_id", "body", "chat_id", "created_at", "id", "kind", "line_id", "private_read", "source_ref", "title", "untrusted"},
		},
		"chat.images": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"author_id", "bytes", "chat_id", "created_at", "id", "line_id", "mime"},
			Insert: []string{"author_id", "bytes", "chat_id", "created_at", "id", "line_id", "mime"},
		},
		"chat.goose_checksums":  {},
		"chat.goose_db_version": {},
		"chat.holds": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"action", "calls", "chat_id", "created_at", "decided_at", "hold_turn_seq", "id", "line_id", "preview", "reason", "state", "untrusted_origin", "user_id"},
			Insert: []string{"action", "calls", "chat_id", "created_at", "decided_at", "hold_turn_seq", "id", "line_id", "preview", "reason", "state", "untrusted_origin", "user_id"},
			Update: []string{"decided_at", "state"},
		},
		"chat.lines": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"agent_id", "at", "attachments", "attempts", "author_id", "body", "body_tsv", "cache_read", "cache_write", "chat_id", "citations", "context_tokens", "context_window", "cost_micro_usd", "duration_ms", "estimated", "feed_id", "id", "input_tokens", "model", "output_tokens", "pin_account_id", "pin_model", "price_source", "reasoning", "reply_to", "role", "route", "seq", "status", "tokens"},
			Insert: []string{"agent_id", "at", "attachments", "attempts", "author_id", "body", "body_tsv", "cache_read", "cache_write", "chat_id", "citations", "context_tokens", "context_window", "cost_micro_usd", "duration_ms", "estimated", "feed_id", "id", "input_tokens", "model", "output_tokens", "pin_account_id", "pin_model", "price_source", "reasoning", "reply_to", "role", "route", "seq", "status", "tokens"},
		},
		"chat.runs": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"agent_id", "author_id", "cache_read", "cache_write", "chat_id", "claim", "claim_round", "context_tokens", "context_window", "cost_known", "cost_micro_usd", "created_at", "estimated", "finished_at", "history", "id", "input_tokens", "line_id", "model", "output_tokens", "price_source", "reasoning", "round", "round_seq", "state", "tokens", "usage_arrived"},
			Insert: []string{"agent_id", "author_id", "cache_read", "cache_write", "chat_id", "claim", "claim_round", "context_tokens", "context_window", "cost_known", "cost_micro_usd", "created_at", "estimated", "finished_at", "history", "id", "input_tokens", "line_id", "model", "output_tokens", "price_source", "reasoning", "round", "round_seq", "state", "tokens", "usage_arrived"},
			Update: []string{"cache_read", "cache_write", "claim", "claim_round", "context_tokens", "context_window", "cost_known", "cost_micro_usd", "created_at", "estimated", "finished_at", "history", "input_tokens", "model", "output_tokens", "price_source", "reasoning", "round", "round_seq", "state", "tokens", "usage_arrived"},
		},
		"chat.tool_allowances": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"chat_id", "created_at", "tool", "user_id"},
			Insert: []string{"chat_id", "created_at", "tool", "user_id"},
		},
		"chat.turns": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"author_id", "body", "cache_read", "cache_write", "chat_id", "context_window", "cost_micro_usd", "created_at", "estimated", "id", "input_tokens", "is_error", "line_id", "model", "offloaded", "output_tokens", "price_source", "private_read", "reasoning", "role", "seq", "tainted", "tool_calls", "tool_id", "tool_name", "usage_arrived"},
			Insert: []string{"author_id", "body", "cache_read", "cache_write", "chat_id", "context_window", "cost_micro_usd", "created_at", "estimated", "id", "input_tokens", "is_error", "line_id", "model", "offloaded", "output_tokens", "price_source", "private_read", "reasoning", "role", "seq", "tainted", "tool_calls", "tool_id", "tool_name", "usage_arrived"},
		},
		"decisions.gates": {
			Table:  []string{"INSERT", "SELECT", "UPDATE"},
			Select: []string{"bar", "fingerprint", "hit", "kind", "route", "total", "updated_at", "verdict"},
			Insert: []string{"bar", "fingerprint", "hit", "kind", "route", "total", "updated_at", "verdict"},
			Update: []string{"bar", "fingerprint", "hit", "kind", "route", "total", "updated_at", "verdict"},
		},
		"decisions.goose_checksums":  {},
		"decisions.goose_db_version": {},
		"gateway.account_models_seen": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"account_id", "context_length", "created", "display_name", "modalities", "model_id", "position", "pricing", "seen_at"},
			Insert: []string{"account_id", "context_length", "created", "display_name", "modalities", "model_id", "position", "pricing", "seen_at"},
		},
		"gateway.catalog_meta": {},
		// Brain writes a saved key and its wrap, and reads back no part of either.
		"gateway.credentials": {
			Table:  []string{"DELETE"},
			Select: []string{"created_at", "key_id", "ref"},
			Insert: []string{"ciphertext", "created_at", "key_id", "nonce", "ref", "wrap_nonce", "wrapped_key"},
			Update: []string{"ciphertext", "created_at", "key_id", "nonce", "wrap_nonce", "wrapped_key"},
		},
		"gateway.embedding_reindex": {
			Table:  []string{"SELECT"},
			Select: []string{"account_id", "done", "error", "failing_since", "finished_at", "id", "model", "progress_at", "run_id", "started_at", "started_by", "state", "total"},
		},
		"gateway.goose_checksums":  {},
		"gateway.goose_db_version": {},
		"gateway.ledger": {
			Table:  []string{"SELECT"},
			Select: []string{"agent_id", "at", "automation_id", "cache_read", "cache_write", "cache_write_1h", "charged_to_limit", "claim_token", "cost_micro_usd", "estimated", "failure_class", "hold_id", "id", "input_tokens", "latency_ms", "link_position", "list_cost_micro_usd", "model", "output_tokens", "owner_team_id", "parent_run_id", "plan_kind", "price_source", "price_version", "provider_account_id", "reasoning", "route", "run_id", "service_tier", "source", "source_id", "unknown_notified_at", "usage_arrived", "user_id"},
		},
		"gateway.price_overrides": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"account_id", "cache_read_micro_usd_per_mtok", "cache_write_micro_usd_per_mtok", "input_micro_usd_per_mtok", "model", "output_micro_usd_per_mtok", "updated_at", "updated_by"},
			Insert: []string{"account_id", "cache_read_micro_usd_per_mtok", "cache_write_micro_usd_per_mtok", "input_micro_usd_per_mtok", "model", "output_micro_usd_per_mtok", "updated_at", "updated_by"},
			Update: []string{"account_id", "cache_read_micro_usd_per_mtok", "cache_write_micro_usd_per_mtok", "input_micro_usd_per_mtok", "model", "output_micro_usd_per_mtok", "updated_at", "updated_by"},
		},
		"gateway.price_tiers": {
			Table:  []string{"SELECT"},
			Select: []string{"cache_read_usd_per_mtok", "cache_write_usd_per_mtok", "context_min_tokens", "input_usd_per_mtok", "model", "output_usd_per_mtok", "vendor"},
		},
		"gateway.prices": {
			Table:  []string{"SELECT"},
			Select: []string{"cache_read_usd_per_mtok", "cache_write_usd_per_mtok", "capabilities", "context_window", "input_usd_per_mtok", "inputs", "kind", "lifecycle", "max_output", "model", "output_usd_per_mtok", "outputs", "reasoning", "retires_at", "vendor", "version"},
		},
		"gateway.provider_accounts": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"adapter", "base_url", "checked_at", "credential_ref", "enabled", "house", "id", "key_changed_at", "key_changed_by", "key_hint", "name", "notified_causes", "owner_user_id", "plan_kind", "pricing_models", "pricing_provider", "provider", "status", "status_started_at", "team_ids", "updated_at", "visibility"},
			Insert: []string{"adapter", "base_url", "checked_at", "credential_ref", "enabled", "house", "id", "key_changed_at", "key_changed_by", "key_hint", "name", "notified_causes", "owner_user_id", "plan_kind", "pricing_models", "pricing_provider", "provider", "status", "status_started_at", "team_ids", "updated_at", "visibility"},
			Update: []string{"base_url", "checked_at", "enabled", "key_changed_at", "key_changed_by", "key_hint", "name", "plan_kind", "status", "status_started_at", "team_ids", "updated_at", "visibility"},
		},
		"gateway.provider_models": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"account_id", "listed", "misses", "model", "position", "retired"},
			Insert: []string{"account_id", "listed", "misses", "model", "position", "retired"},
		},
		"gateway.sandbox_credential_refs": {},
		"gateway.route_links": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"id", "model", "position", "provider_account_id", "required_capabilities", "retry_budget", "route_id", "weight"},
			Insert: []string{"id", "model", "position", "provider_account_id", "required_capabilities", "retry_budget", "route_id", "weight"},
			Update: []string{"id", "model", "position", "provider_account_id", "required_capabilities", "retry_budget", "route_id", "weight"},
		},
		"gateway.routes": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"capability", "decision", "id", "installed", "name", "owner_user_id", "team_ids", "updated_at", "visibility"},
			Insert: []string{"capability", "decision", "id", "installed", "name", "owner_user_id", "team_ids", "updated_at", "visibility"},
			Update: []string{"capability", "decision", "name", "team_ids", "updated_at", "visibility"},
		},
		"gateway.tool_bundle_tools": {},
		"gateway.tool_bundles":      {},
		"gateway.usage_daily": {
			Table:  []string{"SELECT"},
			Select: []string{"agent_id", "cache_read", "cache_write", "cache_write_1h", "calls", "cost_micro_usd", "day", "errors", "estimated", "input_tokens", "list_cost_micro_usd", "model", "output_tokens", "owner_team_id", "plan_kind", "provider_account_id", "reasoning", "source", "unpriced_calls", "user_id"},
		},
		"gateway.usage_daily_state": {
			Table:  []string{"SELECT"},
			Select: []string{"id", "rolled_through", "time_zone", "updated_at"},
		},
		"gateway.usage_holds": {},
		"gateway.usage_limits": {
			Select: []string{"amount_micro_usd", "kind", "subject_id", "updated_at"},
		},
		"gateway.usage_notices": {},
		"gateway.usage_spend": {
			Select: []string{"held_micro_usd", "kind", "period_start", "spent_micro_usd", "subject_id"},
		},
		"identity.api_tokens": {
			Table:  []string{"DELETE"},
			Select: []string{"created_at", "expires_at", "id", "last_used_at", "name", "scope", "user_id"},
			Update: []string{"last_used_at"},
		},
		"identity.connector_grants": {
			Table:  []string{"SELECT"},
			Select: []string{"changes", "connector", "reads", "resource_ids", "resource_scope", "user_id"},
		},
		"identity.goose_checksums":  {},
		"identity.goose_db_version": {},
		"identity.passkeys": {
			Table:  []string{"SELECT"},
			Select: []string{"aaguid", "attestation", "backup_eligible", "backup_state", "created_at", "credential_id", "id", "last_used_at", "name", "public_key", "sign_count", "transports", "user_id"},
		},
		"identity.password_verify_window": {},
		"identity.provision_nonces":       {},
		"identity.roles": {
			Table:  []string{"SELECT"},
			Select: []string{"id", "key", "name", "permissions"},
		},
		"identity.sessions": {
			Table:  []string{"DELETE"},
			Select: []string{"created_at", "expires_at", "id", "last_seen_at", "sign_in_method", "signed_in_at", "user_agent", "user_id"},
			Update: []string{"last_seen_at"},
		},
		"identity.shares": {
			Table:  []string{"SELECT"},
			Select: []string{"granted_by", "grantee_role_id", "id", "level", "object_id", "object_type", "team_id", "user_id"},
		},
		"identity.sign_in_links": {
			Table:  []string{"DELETE"},
			Select: []string{"expires_at", "id", "purpose", "used_at", "user_id"},
		},
		"identity.team_members": {
			Table:  []string{"SELECT"},
			Select: []string{"team_id", "user_id"},
		},
		"identity.teams": {
			Table:  []string{"SELECT"},
			Select: []string{"external_id", "id", "name"},
		},
		"identity.throttle": {},
		"identity.users": {
			Select: []string{"avatar_key", "disabled_at", "email_hash", "email_hash_key_id", "external_id", "id", "invited_at", "joined_at", "locale", "name", "passkey_offered_at", "role_id", "time_zone", "webauthn_handle"},
			Update: []string{"joined_at", "passkey_offered_at", "password_hash", "webauthn_handle"},
		},
		"identity.webauthn_challenges": {
			Table:  []string{"DELETE"},
			Select: []string{"expires_at", "purpose", "user_id"},
		},
		"identity.workspace": {
			Table:  []string{"SELECT"},
			Select: []string{"allow_member_agents", "allow_member_connectors", "allow_member_providers", "allow_member_routes", "audit_client_details", "default_agent_id", "default_route", "embed_account_id", "embed_model", "id", "locale", "logo_url", "name", "spend_ceiling_micro_usd", "sso_required", "time_zone", "updated_at"},
			Update: []string{"allow_member_agents", "allow_member_connectors", "allow_member_providers", "allow_member_routes", "audit_client_details", "default_agent_id", "default_route", "locale", "logo_url", "name", "sso_required", "time_zone", "updated_at"},
		},
		"knowledge.chunks": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"body", "body_tsv", "context_prefix", "embedding", "embedding_model", "folder_id", "heading_path", "language", "prefix_tsv", "revision", "seq", "source_id", "trust"},
			Insert: []string{"body", "body_tsv", "context_prefix", "embedding", "embedding_model", "folder_id", "heading_path", "language", "prefix_tsv", "revision", "seq", "source_id", "trust"},
			Update: []string{"context_prefix", "embedding", "embedding_model"},
		},
		"knowledge.chunk_vectors_next": {},
		"knowledge.folders": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"id", "name", "object_type", "owner_user_id", "visibility", "visibility_team_id"},
			Insert: []string{"id", "name", "object_type", "owner_user_id", "visibility", "visibility_team_id"},
			Update: []string{"id", "name", "object_type", "visibility", "visibility_team_id"},
		},
		"knowledge.goose_checksums":  {},
		"knowledge.goose_db_version": {},
		"knowledge.sources": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"blob_key", "body", "enrich_run", "error", "folder_id", "id", "kind", "language", "provenance", "revision", "sha256", "source_ref", "status", "title", "updated_at"},
			Insert: []string{"blob_key", "body", "enrich_run", "error", "folder_id", "id", "kind", "language", "provenance", "revision", "sha256", "source_ref", "status", "title", "updated_at"},
			Update: []string{"blob_key", "body", "enrich_run", "error", "kind", "language", "provenance", "revision", "sha256", "source_ref", "status", "title", "updated_at"},
		},
		"memory.extracts": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"created_at", "source_id", "source_kind", "source_seq", "user_id"},
			Insert: []string{"created_at", "source_id", "source_kind", "source_seq", "user_id"},
		},
		"memory.facts": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"attribute", "claim", "claim_hash", "claim_tsv", "created_at", "embedding", "embedding_model", "id", "invalid_at", "last_confirmed_at", "many", "source_id", "source_kind", "source_seq", "subject_id", "superseded_by", "trust", "user_id", "valid_from"},
			Insert: []string{"attribute", "claim", "claim_hash", "claim_tsv", "created_at", "embedding", "embedding_model", "id", "invalid_at", "last_confirmed_at", "many", "source_id", "source_kind", "source_seq", "subject_id", "superseded_by", "trust", "user_id", "valid_from"},
			Update: []string{"embedding", "embedding_model", "invalid_at", "last_confirmed_at", "superseded_by"},
		},
		"memory.fact_vectors_next": {},
		"memory.goose_checksums":   {},
		"memory.goose_db_version":  {},
		"memory.profiles": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"body", "updated_at", "user_id"},
			Insert: []string{"body", "updated_at", "user_id"},
			Update: []string{"body", "updated_at"},
		},
		"memory.subjects": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"aliases", "created_at", "id", "identity_id", "identity_kind", "name", "user_id"},
			Insert: []string{"aliases", "created_at", "id", "identity_id", "identity_kind", "name", "user_id"},
			Update: []string{"aliases", "name"},
		},
		"notices.goose_checksums":  {},
		"notices.goose_db_version": {},
		"notices.notifications": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"created_at", "dismissed_at", "id", "kind", "task_id", "title", "user_id"},
			Insert: []string{"created_at", "dismissed_at", "id", "kind", "task_id", "title", "user_id"},
			Update: []string{"dismissed_at"},
		},
		"platform.goose_checksums":  {},
		"platform.goose_db_version": {},
		"platform.outbox": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"created_at", "id", "payload", "processed_at", "topic"},
			Insert: []string{"created_at", "id", "payload", "processed_at", "topic"},
			Update: []string{"created_at", "id", "payload", "processed_at", "topic"},
		},
		"platform.river_job": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"args", "attempt", "attempted_at", "attempted_by", "created_at", "errors", "finalized_at", "id", "kind", "max_attempts", "metadata", "priority", "queue", "scheduled_at", "state", "tags", "unique_key", "unique_states"},
			Insert: []string{"args", "attempt", "attempted_at", "attempted_by", "created_at", "errors", "finalized_at", "id", "kind", "max_attempts", "metadata", "priority", "queue", "scheduled_at", "state", "tags", "unique_key", "unique_states"},
			Update: []string{"args", "attempt", "attempted_at", "attempted_by", "created_at", "errors", "finalized_at", "id", "kind", "max_attempts", "metadata", "priority", "queue", "scheduled_at", "state", "tags", "unique_key", "unique_states"},
		},
		"platform.river_leader": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"elected_at", "expires_at", "leader_id", "name"},
			Insert: []string{"elected_at", "expires_at", "leader_id", "name"},
			Update: []string{"elected_at", "expires_at", "leader_id", "name"},
		},
		"platform.river_migration": {},
		"platform.river_notification": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"created_at", "id", "payload", "topic"},
			Insert: []string{"created_at", "id", "payload", "topic"},
			Update: []string{"created_at", "id", "payload", "topic"},
		},
		"platform.river_queue": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"created_at", "metadata", "name", "paused_at", "updated_at"},
			Insert: []string{"created_at", "metadata", "name", "paused_at", "updated_at"},
			Update: []string{"created_at", "metadata", "name", "paused_at", "updated_at"},
		},
		"runtime.goose_checksums":  {},
		"runtime.goose_db_version": {},
		"runtime.task_sandboxes": {
			Table:  []string{"DELETE"},
			Select: []string{"created_at", "expires_at", "ready_at", "sandbox_id", "task_id"},
			Insert: []string{"created_at", "expires_at", "proxy_secret_hash", "sandbox_id", "task_id"},
			Update: []string{"expires_at"},
		},
		"tasks.action_logs": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"action", "call_id", "completed_at", "dry_run", "error_text", "executed_at", "preview", "response_digest", "run_id", "scope_id", "state", "task_id", "tool_name", "untrusted_origin", "user_id"},
			Insert: []string{"action", "call_id", "completed_at", "dry_run", "error_text", "executed_at", "preview", "response_digest", "run_id", "scope_id", "state", "task_id", "tool_name", "untrusted_origin", "user_id"},
			Update: []string{"completed_at", "error_text", "response_digest", "state"},
		},
		"tasks.approvals": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"action", "answer", "calls", "created_at", "decided_at", "from_status", "id", "preview", "reason", "state", "task_id", "tool", "untrusted_origin", "user_id"},
			Insert: []string{"action", "answer", "calls", "created_at", "decided_at", "from_status", "id", "preview", "reason", "state", "task_id", "tool", "untrusted_origin", "user_id"},
			Update: []string{"answer", "decided_at", "state"},
		},
		"tasks.automation_fires": {
			Table:  []string{"SELECT"},
			Select: []string{"automation_id", "dedup_key", "fired_at", "outcome", "reason", "task_id"},
			Insert: []string{"automation_id", "dedup_key", "outcome", "reason", "task_id"},
		},
		"tasks.automation_opens": {
			Table:  []string{"SELECT"},
			Select: []string{"automation_id", "id", "opened_at"},
		},
		"tasks.automations": {
			Table:  []string{"DELETE"},
			Select: []string{"armed_at", "failures", "id", "kind", "mode", "name", "next_fire_at", "notify", "owner_user_id", "reason", "scheduled_pending", "spec", "template_id", "time_zone"},
			Insert: []string{"kind", "name", "notify", "owner_user_id", "spec", "template_id", "time_zone"},
			Update: []string{"kind", "mode", "name", "notify", "owner_user_id", "reason", "spec", "time_zone"},
		},
		"tasks.chat_events": {
			Table:  []string{"SELECT"},
			Select: []string{"at", "body", "from_parent", "id", "seq", "task_id"},
			Insert: []string{"body", "seq", "task_id"},
		},
		"tasks.checks": {
			Table:  []string{"SELECT"},
			Select: []string{"at", "batch", "code", "criterion", "digest", "excerpt", "kind", "model", "name", "regressed", "same_model", "seq", "task_id", "unit", "verdict"},
		},
		"tasks.review_findings": {
			Table:  []string{"SELECT"},
			Select: []string{"at", "blocking", "criterion", "detail", "evidence", "plan_digest", "round", "seq", "settled_by", "state", "task_id", "title", "unit"},
			Update: []string{"settled_by", "state"},
		},
		"tasks.findings": {
			Table:  []string{"SELECT"},
			Select: []string{"body", "created_at", "id", "kind", "private_read", "run_id", "source_ref", "task_id", "title", "untrusted"},
		},
		"tasks.goose_checksums":  {},
		"tasks.goose_db_version": {},
		"tasks.orphan_charges":   {},
		"tasks.run_events": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"at", "from_state", "id", "input", "run_id", "seq", "to_state"},
			Insert: []string{"at", "from_state", "id", "input", "run_id", "seq", "to_state"},
		},
		"tasks.run_history": {},
		"tasks.runs": {
			Select: []string{"created_at", "id", "msg_seq", "state", "task_id", "turn_seq"},
			Insert: []string{"created_at", "id", "state", "task_id"},
			Update: []string{"state"},
		},
		"tasks.settlements": {},
		"tasks.task_events": {
			Table:  []string{"INSERT", "SELECT"},
			Select: []string{"actor", "at", "from_status", "id", "input", "seq", "task_id", "to_status"},
			Insert: []string{"actor", "at", "from_status", "id", "input", "seq", "task_id", "to_status"},
		},
		"tasks.tasks": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"agent_id", "agent_version", "allow", "automation_id", "awaiting", "budget", "cause", "claim_token", "decision_seen", "dry_run", "failures", "flow", "goal", "held", "id", "last_gap", "lease_until", "object_type", "open_digest", "open_key", "owner_user_id", "parent_id", "parent_seen", "passes", "pause_reason", "paused", "plan", "plan_approval", "plan_digest", "private_read", "replanned", "repo", "reserved", "result", "runner_owned", "source_chat_id", "spent", "stalls", "status", "tainted", "template_id", "up_to_line_id", "updated_at", "visibility", "visibility_team_id", "worktree"},
			Insert: []string{"agent_id", "agent_version", "allow", "automation_id", "awaiting", "budget", "cause", "claim_token", "decision_seen", "dry_run", "failures", "flow", "goal", "held", "id", "last_gap", "lease_until", "object_type", "open_digest", "open_key", "owner_user_id", "parent_id", "parent_seen", "passes", "pause_reason", "paused", "plan", "plan_approval", "plan_digest", "private_read", "replanned", "repo", "reserved", "result", "runner_owned", "source_chat_id", "spent", "stalls", "status", "tainted", "template_id", "up_to_line_id", "updated_at", "visibility", "visibility_team_id", "worktree"},
			Update: []string{"allow", "automation_id", "budget", "cause", "goal", "id", "object_type", "parent_id", "paused", "result", "status", "updated_at", "visibility", "visibility_team_id", "worktree"},
		},
		"tasks.template_deliveries": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"seq", "target", "template_id"},
			Insert: []string{"seq", "target", "template_id"},
			Update: []string{"seq", "target", "template_id"},
		},
		"tasks.template_steps": {
			Table:  []string{"DELETE", "INSERT", "SELECT", "UPDATE"},
			Select: []string{"seq", "template_id", "title"},
			Insert: []string{"seq", "template_id", "title"},
			Update: []string{"seq", "template_id", "title"},
		},
		"tasks.templates": {
			Table:  []string{"DELETE", "INSERT", "SELECT"},
			Select: []string{"agent_id", "budget", "goal", "id", "owner_user_id", "updated_at"},
			Insert: []string{"agent_id", "budget", "goal", "id", "owner_user_id", "updated_at"},
			Update: []string{"agent_id", "budget", "goal", "updated_at"},
		},
		"tasks.turns": {
			Table:  []string{"SELECT"},
			Select: []string{"actor", "body", "cost_micro_usd", "created_at", "id", "input_tokens", "is_error", "model", "offloaded", "output_tokens", "private_read", "role", "run_id", "seq", "tainted", "task_id", "tool_calls", "tool_id", "tool_name"},
		},
		"tasks.live_turns": {
			Table:  []string{"SELECT"},
			Select: []string{"body", "id", "private_read", "task_id", "updated_at"},
		},
	}

	gotPrivs := grantMap(t, owner, "upmo_app", wantSchemas)
	compareGrantMap(t, "upmo_app", gotPrivs, wantPrivs)
	// A fire outcome changes only through a definer, never a direct update.
	var fireUpdate bool
	if err := owner.QueryRow(ctx, `SELECT has_any_column_privilege('upmo_app', 'tasks.automation_fires', 'UPDATE')`).Scan(&fireUpdate); err != nil || fireUpdate {
		t.Fatalf("upmo_app UPDATE on tasks.automation_fires = %t, %v, want false", fireUpdate, err)
	}
	// The spend limit notice markers are the worker's alone.
	for _, role := range []string{"upmo_app", "upmo_gateway"} {
		var granted bool
		if err := owner.QueryRow(ctx, `
			SELECT has_table_privilege($1, 'gateway.usage_notices', 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE')
			    OR has_any_column_privilege($1, 'gateway.usage_notices', 'SELECT, INSERT, UPDATE')`, role).Scan(&granted); err != nil {
			t.Fatal(err)
		}
		if granted {
			t.Errorf("%s has a privilege on gateway.usage_notices, want none", role)
		}
	}
	var redactedTurnsAppExec, redactedTurnsPublicExec bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
		       EXISTS (
		         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
		         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		       )
		FROM pg_catalog.pg_proc AS p
		WHERE p.oid = 'chat.redacted_turn_metadata(uuid)'::regprocedure`).Scan(&redactedTurnsAppExec, &redactedTurnsPublicExec); err != nil {
		t.Fatal(err)
	}
	if !redactedTurnsAppExec || redactedTurnsPublicExec {
		t.Fatalf("chat.redacted_turn_metadata EXECUTE: upmo_app=%t PUBLIC=%t, want true/false", redactedTurnsAppExec, redactedTurnsPublicExec)
	}
	var branchAppExec, branchPublicExec bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
		       EXISTS (
		         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
		         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		       )
		FROM pg_catalog.pg_proc AS p
		WHERE p.oid = 'chat.branch_chat(uuid, uuid)'::regprocedure`).Scan(&branchAppExec, &branchPublicExec); err != nil {
		t.Fatal(err)
	}
	if !branchAppExec || branchPublicExec {
		t.Fatalf("chat.branch_chat EXECUTE: upmo_app=%t PUBLIC=%t, want true/false", branchAppExec, branchPublicExec)
	}
	var stripAppExec, stripPublicExec bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
		       EXISTS (
		         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
		         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		       )
		FROM pg_catalog.pg_proc AS p
		WHERE p.oid = 'chat.strip_unread_citations(text)'::regprocedure`).Scan(&stripAppExec, &stripPublicExec); err != nil {
		t.Fatal(err)
	}
	if stripAppExec || stripPublicExec {
		t.Fatalf("chat.strip_unread_citations EXECUTE: upmo_app=%t PUBLIC=%t, want false/false", stripAppExec, stripPublicExec)
	}
	var releaseAppExec, releaseRunnerExec, releasePublicExec, releasePublicACL, releaseDefiner, releasePinned bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
		       has_function_privilege('upmo_runner', p.oid, 'EXECUTE'),
		       has_function_privilege('public', p.oid, 'EXECUTE'),
		       EXISTS (
		         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
		         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		       ),
		       p.prosecdef,
		       'search_path=pg_catalog' = ANY (COALESCE(p.proconfig, '{}'))
		FROM pg_catalog.pg_proc AS p
		WHERE p.oid = 'tasks.release_runs(uuid, boolean)'::regprocedure`).Scan(
		&releaseAppExec, &releaseRunnerExec, &releasePublicExec, &releasePublicACL, &releaseDefiner, &releasePinned,
	); err != nil {
		t.Fatal(err)
	}
	if !releaseAppExec || !releaseRunnerExec || releasePublicExec || releasePublicACL || !releaseDefiner || !releasePinned {
		t.Fatalf("tasks.release_runs: upmo_app=%t upmo_runner=%t public=%t public_acl=%t prosecdef=%t search_path=%t, want true/true/false/false/true/true",
			releaseAppExec, releaseRunnerExec, releasePublicExec, releasePublicACL, releaseDefiner, releasePinned)
	}
	var endAppExec, endRunnerExec, endPublicExec, endPublicACL, endDefiner, endPinned bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
		       has_function_privilege('upmo_runner', p.oid, 'EXECUTE'),
		       has_function_privilege('public', p.oid, 'EXECUTE'),
		       EXISTS (
		         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
		         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		       ),
		       p.prosecdef,
		       'search_path=pg_catalog' = ANY (COALESCE(p.proconfig, '{}'))
		FROM pg_catalog.pg_proc AS p
		WHERE p.oid = 'tasks.end_task(uuid)'::regprocedure`).Scan(
		&endAppExec, &endRunnerExec, &endPublicExec, &endPublicACL, &endDefiner, &endPinned,
	); err != nil {
		t.Fatal(err)
	}
	if !endAppExec || endRunnerExec || endPublicExec || endPublicACL || !endDefiner || !endPinned {
		t.Fatalf("tasks.end_task: upmo_app=%t upmo_runner=%t public=%t public_acl=%t prosecdef=%t search_path=%t, want true/false/false/false/true/true",
			endAppExec, endRunnerExec, endPublicExec, endPublicACL, endDefiner, endPinned)
	}
	for _, want := range []struct {
		fn              string
		appExec, runner bool
	}{
		{"identity.lock_live_access(text[])", true, false},
		{"tasks.automation_template(uuid)", true, true},
		{"tasks.count_automation_fire(uuid, boolean)", true, true},
		{"tasks.automations_due(integer)", false, true},
		{"tasks.reassign_automation(uuid, uuid)", true, false},
		{"tasks.cancel_pending_fires(uuid, text)", true, false},
		{"tasks.record_automation_open()", false, false},
	} {
		var appExec, runnerExec, publicExec, publicACL, definer, pinned bool
		if err := owner.QueryRow(ctx, `
			SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
			       has_function_privilege('upmo_runner', p.oid, 'EXECUTE'),
			       has_function_privilege('public', p.oid, 'EXECUTE'),
			       EXISTS (
			         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
			         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
			       ),
			       p.prosecdef,
			       'search_path=pg_catalog' = ANY (COALESCE(p.proconfig, '{}'))
			FROM pg_catalog.pg_proc AS p
			WHERE p.oid = $1::regprocedure`, want.fn).Scan(
			&appExec, &runnerExec, &publicExec, &publicACL, &definer, &pinned,
		); err != nil {
			t.Fatalf("%s: %v", want.fn, err)
		}
		if appExec != want.appExec || runnerExec != want.runner || publicExec || publicACL || !definer || !pinned {
			t.Errorf("%s: app=%t runner=%t public=%t public_acl=%t definer=%t pinned=%t", want.fn, appExec, runnerExec, publicExec, publicACL, definer, pinned)
		}
	}
	automationCatalog(t, owner)
	for _, fn := range []string{
		"runtime.fill_task_sandbox(uuid, text, timestamptz, bytea)",
		"runtime.drop_task_sandbox_claim(uuid, bytea)",
		"runtime.drop_held_task_sandbox(uuid, text)",
		"runtime.ready_task_sandbox(uuid, text)",
		"knowledge.finish_enrichment(uuid, uuid)",
	} {
		var appExec, runnerExec, publicExec, publicACL, definer, pinned bool
		if err := owner.QueryRow(ctx, `
			SELECT has_function_privilege('upmo_app', p.oid, 'EXECUTE'),
			       has_function_privilege('upmo_runner', p.oid, 'EXECUTE'),
			       has_function_privilege('public', p.oid, 'EXECUTE'),
			       EXISTS (
			         SELECT 1 FROM pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) AS acl
			         WHERE acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
			       ),
			       p.prosecdef,
			       'search_path=pg_catalog, pg_temp' = ANY (COALESCE(p.proconfig, '{}'))
			FROM pg_catalog.pg_proc AS p
			WHERE p.oid = $1::regprocedure`, fn).Scan(
			&appExec, &runnerExec, &publicExec, &publicACL, &definer, &pinned,
		); err != nil {
			t.Fatalf("%s: %v", fn, err)
		}
		if !appExec || runnerExec || publicExec || publicACL || !definer || !pinned {
			t.Fatalf("%s: upmo_app=%t upmo_runner=%t public=%t public_acl=%t prosecdef=%t search_path=%t, want true/false/false/false/true/true",
				fn, appExec, runnerExec, publicExec, publicACL, definer, pinned)
		}
	}
}

// automationCatalog checks the triggers of tasks.automations and the policies
// the automation routes need as Postgres stores them: timing, columns,
// command, roles and both expressions.
func automationCatalog(t *testing.T, owner *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for name, want := range map[string]string{
		"tasks_own_template":           "CREATE TRIGGER tasks_own_template BEFORE INSERT ON tasks.automations FOR EACH ROW EXECUTE FUNCTION tasks.own_template()",
		"tasks_own_template_update":    "CREATE TRIGGER tasks_own_template_update AFTER UPDATE OF template_id, owner_user_id ON tasks.automations FOR EACH ROW EXECUTE FUNCTION tasks.own_template()",
		"automations_arm":              "CREATE TRIGGER automations_arm BEFORE INSERT OR UPDATE ON tasks.automations FOR EACH ROW EXECUTE FUNCTION tasks.arm_automation()",
		"automation_fires_record_open": "CREATE TRIGGER automation_fires_record_open AFTER INSERT OR UPDATE OF outcome ON tasks.automation_fires FOR EACH ROW EXECUTE FUNCTION tasks.record_automation_open()",
	} {
		var def, enabled string
		if err := owner.QueryRow(ctx, `
			SELECT pg_get_triggerdef(oid), tgenabled::text
			FROM pg_catalog.pg_trigger
			WHERE tgrelid IN ('tasks.automations'::regclass, 'tasks.automation_fires'::regclass) AND tgname = $1`, name).Scan(&def, &enabled); err != nil {
			t.Errorf("trigger %s: %v", name, err)
		} else if def != want || enabled != "O" {
			t.Errorf("trigger %s = %s enabled %s, want %s enabled O", name, def, enabled, want)
		}
	}

	type policy struct{ kind, cmd, roles, using, check string }
	// A policy that admits the table owner only while a definer holds setting on.
	ownerOnly := func(table, setting string) policy {
		scope := `((CURRENT_USER = pg_get_userbyid(( SELECT pg_class.relowner FROM pg_class WHERE (pg_class.oid = ('` + table + `'::regclass)::oid)))) AND (current_setting('` + setting + `'::text, true) = 'on'::text))`
		return policy{"PERMISSIVE", "ALL", "{public}", scope, scope}
	}
	holds := func(name string) string {
		return `('` + name + `'::text = ANY (string_to_array(NULLIF(current_setting('upmo.allow'::text, true), ''::text), ','::text)))`
	}
	for name, want := range map[string]policy{
		"tasks.automations/automations_delete": {"PERMISSIVE", "DELETE", "{upmo_app}",
			`((owner_user_id = (NULLIF(current_setting('upmo.user_id'::text, true), ''::text))::uuid) AND ` +
				holds("task:view") + ` AND ` + holds("automation:view") + ` AND ` + holds("task:delete") + ` AND ` + holds("automation:delete") + `)`, ""},
		"tasks.automation_opens/automation_opens_owner":                ownerOnly("tasks.automation_opens", "upmo.automation_opens"),
		"tasks.automations/automations_owner_cancel":                   ownerOnly("tasks.automations", "upmo.automation_cancel"),
		"tasks.automation_fires/automation_fires_owner_cancel":         ownerOnly("tasks.automation_fires", "upmo.automation_cancel"),
		"tasks.automations/automations_owner_reassign":                 ownerOnly("tasks.automations", "upmo.automation_reassign"),
		"tasks.templates/templates_owner_reassign":                     ownerOnly("tasks.templates", "upmo.automation_reassign"),
		"tasks.template_steps/template_steps_owner_reassign":           ownerOnly("tasks.template_steps", "upmo.automation_reassign"),
		"tasks.template_deliveries/template_deliveries_owner_reassign": ownerOnly("tasks.template_deliveries", "upmo.automation_reassign"),
		"tasks.automation_fires/automation_fires_owner_reassign":       ownerOnly("tasks.automation_fires", "upmo.automation_reassign"),
	} {
		var got policy
		if err := owner.QueryRow(ctx, `
			SELECT permissive, cmd, roles::text,
			       regexp_replace(COALESCE(qual, ''), '\s+', ' ', 'g'),
			       regexp_replace(COALESCE(with_check, ''), '\s+', ' ', 'g')
			FROM pg_catalog.pg_policies
			WHERE schemaname || '.' || tablename || '/' || policyname = $1`, name).Scan(&got.kind, &got.cmd, &got.roles, &got.using, &got.check); err != nil {
			t.Errorf("policy %s: %v", name, err)
		} else if got != want {
			t.Errorf("policy %s =\n%+v\nwant\n%+v", name, got, want)
		}
	}
}

type rolePrivs struct {
	Table, Select, Insert, Update []string
}

// grantMap reads every table in schemas with role's table privileges and
// column privileges, sorted. A table the role has nothing on is an empty
// entry, so a new table shows up as a difference.
func grantMap(t *testing.T, owner *pgxpool.Pool, role string, schemas []string) map[string]rolePrivs {
	t.Helper()
	ctx := context.Background()
	gotPrivs := map[string]rolePrivs{}
	tblRows, err := owner.Query(ctx, `
		SELECT table_schema || '.' || table_name
		FROM information_schema.tables
		WHERE table_schema = ANY($1)
		  AND table_type IN ('BASE TABLE', 'VIEW')
		ORDER BY 1`, schemas)
	if err != nil {
		t.Fatal(err)
	}
	for tblRows.Next() {
		var tbl string
		if err := tblRows.Scan(&tbl); err != nil {
			tblRows.Close()
			t.Fatal(err)
		}
		gotPrivs[tbl] = rolePrivs{}
	}
	if err := tblRows.Err(); err != nil {
		tblRows.Close()
		t.Fatal(err)
	}
	tblRows.Close()

	tpRows, err := owner.Query(ctx, `
		SELECT table_schema || '.' || table_name, privilege_type
		FROM information_schema.table_privileges
		WHERE grantee = $2 AND table_schema = ANY($1)
		ORDER BY 1, 2`, schemas, role)
	if err != nil {
		t.Fatal(err)
	}
	for tpRows.Next() {
		var tbl, priv string
		if err := tpRows.Scan(&tbl, &priv); err != nil {
			tpRows.Close()
			t.Fatal(err)
		}
		p := gotPrivs[tbl]
		p.Table = append(p.Table, priv)
		gotPrivs[tbl] = p
	}
	if err := tpRows.Err(); err != nil {
		tpRows.Close()
		t.Fatal(err)
	}
	tpRows.Close()

	cpRows, err := owner.Query(ctx, `
		SELECT table_schema || '.' || table_name, column_name, privilege_type
		FROM information_schema.column_privileges
		WHERE grantee = $2 AND table_schema = ANY($1)
		ORDER BY 1, 3, 2`, schemas, role)
	if err != nil {
		t.Fatal(err)
	}
	for cpRows.Next() {
		var tbl, col, priv string
		if err := cpRows.Scan(&tbl, &col, &priv); err != nil {
			cpRows.Close()
			t.Fatal(err)
		}
		p := gotPrivs[tbl]
		switch priv {
		case "SELECT":
			p.Select = append(p.Select, col)
		case "INSERT":
			p.Insert = append(p.Insert, col)
		case "UPDATE":
			p.Update = append(p.Update, col)
		default:
			cpRows.Close()
			t.Fatalf("unexpected column privilege %s on %s.%s", priv, tbl, col)
		}
		gotPrivs[tbl] = p
	}
	if err := cpRows.Err(); err != nil {
		cpRows.Close()
		t.Fatal(err)
	}
	cpRows.Close()

	return gotPrivs
}

func compareGrantMap(t *testing.T, role string, gotPrivs, wantPrivs map[string]rolePrivs) {
	t.Helper()
	for tbl := range gotPrivs {
		if _, ok := wantPrivs[tbl]; !ok {
			t.Errorf("%s: unexpected table %s in schemas", role, tbl)
		}
	}
	var wantTables []string
	for tbl := range wantPrivs {
		wantTables = append(wantTables, tbl)
	}
	sort.Strings(wantTables)
	for _, tbl := range wantTables {
		got, ok := gotPrivs[tbl]
		if !ok {
			t.Errorf("%s: missing table %s in schemas", role, tbl)
			continue
		}
		want := wantPrivs[tbl]
		if !slices.Equal(got.Table, want.Table) {
			t.Errorf("%s: %s table privileges = %v, want %v", role, tbl, got.Table, want.Table)
		}
		if !slices.Equal(got.Select, want.Select) {
			t.Errorf("%s: %s SELECT columns = %v, want %v", role, tbl, got.Select, want.Select)
		}
		if !slices.Equal(got.Insert, want.Insert) {
			t.Errorf("%s: %s INSERT columns = %v, want %v", role, tbl, got.Insert, want.Insert)
		}
		if !slices.Equal(got.Update, want.Update) {
			t.Errorf("%s: %s UPDATE columns = %v, want %v", role, tbl, got.Update, want.Update)
		}
	}
}

// TestRunnerGrantMap pins every table and column privilege upmo_runner holds:
// only what the runner transactions run (Record, the plan and brake writes,
// Spend, Taint and the agent loop's turn commit). It holds nothing on the
// sealed email or password, the credentials, the proxy secret hash or any
// goose table.
func TestRunnerGrantMap(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	schemas := []string{
		"audit", "identity", "memory", "knowledge", "tasks", "chat",
		"decisions", "artifacts", "runtime", "gateway", "notices", "platform", "agents", "worker",
	}
	got := grantMap(t, owner, "upmo_runner", schemas)
	want := map[string]rolePrivs{}
	for tbl := range got {
		want[tbl] = rolePrivs{}
	}
	taskCols := []string{"agent_id", "agent_version", "allow", "automation_id", "awaiting", "budget", "cause", "claim_token", "decision_seen", "dry_run", "failures", "flow", "goal", "held", "id", "last_gap", "lease_until", "object_type", "open_digest", "open_key", "owner_user_id", "parent_id", "parent_seen", "passes", "pause_reason", "paused", "plan", "plan_approval", "plan_digest", "private_read", "replanned", "repo", "reserved", "result", "runner_owned", "source_chat_id", "spent", "stalls", "status", "tainted", "template_id", "up_to_line_id", "updated_at", "visibility", "visibility_team_id", "worktree"}
	want["tasks.tasks"] = rolePrivs{
		Table:  []string{"SELECT"},
		Select: taskCols,
		Insert: []string{"agent_id", "allow", "automation_id", "budget", "goal", "owner_user_id", "plan_approval", "runner_owned", "status", "tainted", "visibility"},
		Update: []string{"awaiting", "cause", "claim_token", "decision_seen", "failures", "last_gap", "lease_until", "parent_seen", "passes", "paused", "plan", "plan_digest", "private_read", "replanned", "reserved", "result", "spent", "stalls", "status", "tainted", "updated_at"},
	}
	checkCols := []string{"at", "batch", "code", "criterion", "digest", "excerpt", "kind", "model", "name", "regressed", "same_model", "seq", "task_id", "unit", "verdict"}
	want["tasks.checks"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: checkCols, Insert: checkCols}
	findingCols := []string{"at", "blocking", "criterion", "detail", "evidence", "plan_digest", "round", "seq", "settled_by", "state", "task_id", "title", "unit"}
	want["tasks.review_findings"] = rolePrivs{
		Table:  []string{"SELECT"},
		Select: findingCols,
		Insert: []string{"blocking", "criterion", "detail", "evidence", "round", "seq", "task_id", "title", "unit"},
		Update: []string{"round", "state"},
	}
	findingsTableCols := []string{"body", "created_at", "id", "kind", "private_read", "run_id", "source_ref", "task_id", "title", "untrusted"}
	want["tasks.findings"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: findingsTableCols, Insert: findingsTableCols}
	turnCols := []string{"actor", "body", "cost_micro_usd", "created_at", "id", "input_tokens", "is_error", "model", "offloaded", "output_tokens", "private_read", "role", "run_id", "seq", "tainted", "task_id", "tool_calls", "tool_id", "tool_name"}
	want["tasks.turns"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: turnCols, Insert: turnCols}
	liveCols := []string{"body", "id", "private_read", "task_id", "updated_at"}
	want["tasks.live_turns"] = rolePrivs{Table: []string{"INSERT", "SELECT", "UPDATE"}, Select: liveCols, Insert: liveCols, Update: liveCols}
	approvalCols := []string{"action", "answer", "calls", "created_at", "decided_at", "from_status", "id", "preview", "reason", "state", "task_id", "tool", "untrusted_origin", "user_id"}
	want["tasks.approvals"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: approvalCols, Insert: approvalCols, Update: []string{"decided_at", "state"}}
	eventCols := []string{"actor", "at", "from_status", "id", "input", "seq", "task_id", "to_status"}
	want["tasks.task_events"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: eventCols, Insert: eventCols}
	runCols := []string{"created_at", "id", "msg_seq", "snoozes", "state", "task_id", "turn_seq"}
	want["tasks.runs"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: runCols, Insert: runCols, Update: []string{"msg_seq", "snoozes", "turn_seq"}}
	runEventCols := []string{"at", "from_state", "id", "input", "run_id", "seq", "to_state"}
	want["tasks.run_events"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: runEventCols, Insert: runEventCols}
	runHistoryCols := []string{"history", "run_id", "updated_at"}
	want["tasks.run_history"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: runHistoryCols, Insert: runHistoryCols, Update: []string{"history", "updated_at"}}
	settlementCols := []string{"amount", "at", "claim_token", "task_id"}
	want["tasks.settlements"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: settlementCols, Insert: settlementCols, Update: []string{"amount"}}
	orphanChargeCols := []string{"amount", "created_at", "task_id", "token"}
	want["tasks.orphan_charges"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: orphanChargeCols, Insert: orphanChargeCols}
	automationCols := []string{"armed_at", "id", "kind", "mode", "next_fire_at", "owner_user_id", "reason", "scheduled_pending", "spec", "time_zone"}
	want["tasks.automations"] = rolePrivs{Select: automationCols, Update: []string{"mode", "next_fire_at", "scheduled_pending"}}
	fireCols := []string{"automation_id", "dedup_key", "fired_at", "outcome", "reason", "task_id"}
	want["tasks.automation_fires"] = rolePrivs{Table: []string{"SELECT"}, Select: fireCols, Insert: []string{"automation_id", "dedup_key", "outcome", "reason", "task_id"}, Update: []string{"outcome", "reason", "task_id"}}
	want["tasks.automation_opens"] = rolePrivs{Table: []string{"SELECT"}, Select: []string{"automation_id", "id", "opened_at"}}
	want["audit.pending"] = rolePrivs{
		Table:  []string{"INSERT"},
		Insert: []string{"action", "actor_id", "actor_role_id", "actor_type", "changes", "credential_id", "credential_type", "id", "occurred_at", "outcome", "reason", "request_id", "service", "source_ip", "target_id", "target_type", "user_agent"},
	}
	chatEventCols := []string{"at", "body", "from_parent", "id", "seq", "task_id"}
	want["tasks.chat_events"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: chatEventCols, Insert: chatEventCols}
	riverJobCols := []string{"args", "attempt", "attempted_at", "attempted_by", "created_at", "errors", "finalized_at", "id", "kind", "max_attempts", "metadata", "priority", "queue", "scheduled_at", "state", "tags", "unique_key", "unique_states"}
	want["platform.river_job"] = rolePrivs{Table: []string{"INSERT", "SELECT"}, Select: riverJobCols, Insert: riverJobCols}
	compareGrantMap(t, "upmo_runner", got, want)

	runner := pgtest.Login(t, owner, "upmo_runner")
	for _, stmt := range []string{
		`SELECT * FROM audit.pending`,
		`SELECT * FROM audit.events`,
		`SELECT * FROM audit.head`,
		`SELECT * FROM audit.push_cursor`,
		`SELECT * FROM audit.goose_db_version`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'brain', '{"fields":[],"values":{}}'::jsonb)`,
		`SELECT id FROM identity.users`,
		`SELECT id FROM identity.roles`,
		`SELECT team_id FROM identity.team_members`,
		`SELECT email FROM identity.users`,
		`SELECT password_hash FROM identity.users`,
		`SELECT * FROM gateway.credentials`,
		`SELECT * FROM gateway.ledger`,
		`SELECT proxy_secret_hash FROM runtime.task_sandboxes`,
		`SELECT * FROM tasks.goose_db_version`,
		`UPDATE platform.river_job SET state = DEFAULT WHERE false`,
		`DELETE FROM platform.river_job WHERE false`,
		`SELECT * FROM platform.river_migration`,
		`SELECT * FROM platform.river_leader`,
		`SELECT * FROM platform.outbox`,
	} {
		if _, err := runner.Exec(ctx, stmt); pgCode(err) != "42501" {
			t.Errorf("runner %q = %v, want 42501", stmt, err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO audit.pending (service, action, outcome, actor_type, credential_type, target_type, target_id) VALUES ('brain', 'task.share', 'success', 'system', 'service', 'task', 'task-id')`,
		`INSERT INTO audit.pending (service, action, outcome, actor_type, credential_type, target_type, target_id) VALUES ('gateway', 'task.settle', 'success', 'system', 'service', 'task', 'task-id')`,
		`INSERT INTO audit.pending (service, action, outcome, actor_type, credential_type, target_type, target_id) VALUES ('brain', 'task.settle', 'success', 'system', 'service', 'user', 'task-id')`,
		`INSERT INTO audit.pending (service, action, outcome, actor_type, credential_type, target_type, target_id) VALUES ('brain', 'task.settle', 'success', 'system', 'service', 'task', '')`,
		`UPDATE tasks.chat_events SET body = 'x' WHERE false`,
		`DELETE FROM tasks.chat_events WHERE false`,
	} {
		if _, err := runner.Exec(ctx, stmt); pgCode(err) != "42501" {
			t.Errorf("runner %q = %v, want 42501", stmt, err)
		}
	}
	rows, err := runner.Query(ctx, `SELECT * FROM identity.runner_access('00000000-0000-0000-0000-000000000000'::uuid)`)
	if err != nil {
		t.Fatalf("runner execute identity.runner_access: %v", err)
	}
	rows.Close()
	for _, role := range []string{"upmo_app", "upmo_gateway", "upmo_sandbox", "upmo_runner"} {
		var canExecute bool
		if err := owner.QueryRow(ctx, `SELECT has_function_privilege($1, 'identity.runner_access(uuid)', 'EXECUTE')`, role).Scan(&canExecute); err != nil {
			t.Fatal(err)
		}
		if canExecute != (role == "upmo_runner") {
			t.Errorf("%s execute identity.runner_access = %t, want %t", role, canExecute, role == "upmo_runner")
		}
		if err := owner.QueryRow(ctx, `SELECT has_function_privilege($1, 'identity.lock_live_access(text[])', 'EXECUTE')`, role).Scan(&canExecute); err != nil {
			t.Fatal(err)
		}
		if canExecute != (role == "upmo_app") {
			t.Errorf("%s execute identity.lock_live_access = %t, want %t", role, canExecute, role == "upmo_app")
		}
	}
	appPool := pgtest.AppLogin(t, owner)
	if _, err := appPool.Exec(ctx, `SELECT * FROM identity.runner_access('00000000-0000-0000-0000-000000000000'::uuid)`); pgCode(err) != "42501" {
		t.Fatalf("app execute identity.runner_access = %v, want 42501", err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at, disabled_at)
		SELECT people.id, people.email, people.email_hash, 'test', people.name, role.id,
		       CASE WHEN people.joined THEN now() END,
		       CASE WHEN people.disabled THEN now() END
		FROM (VALUES
		 ('018f3b2c-7a10-7c4a-8e11-555555555551'::uuid, 'runner-member@example.test', decode(repeat('51',32),'hex'), 'Runner member', 'member', true, false),
		 ('018f3b2c-7a10-7c4a-8e11-555555555552'::uuid, 'runner-admin@example.test', decode(repeat('52',32),'hex'), 'Runner admin', 'admin', true, false),
		 ('018f3b2c-7a10-7c4a-8e11-555555555553'::uuid, 'runner-viewer@example.test', decode(repeat('53',32),'hex'), 'Runner viewer', 'viewer', true, false),
		 ('018f3b2c-7a10-7c4a-8e11-555555555554'::uuid, 'runner-disabled@example.test', decode(repeat('54',32),'hex'), 'Runner disabled', 'member', true, true),
		 ('018f3b2c-7a10-7c4a-8e11-555555555555'::uuid, 'runner-unjoined@example.test', decode(repeat('55',32),'hex'), 'Runner unjoined', 'member', false, false),
		 ('018f3b2c-7a10-7c4a-8e11-555555555556'::uuid, 'runner-install-owner@example.test', decode(repeat('56',32),'hex'), 'Runner install owner', 'owner', true, false)
		) AS people(id, email, email_hash, name, role_key, joined, disabled)
		JOIN identity.roles AS role ON role.key = people.role_key`); err != nil {
		t.Fatal(err)
	}
	teamID := "018f3b2c-7a10-7c4a-8e11-555555555557"
	if _, err := owner.Exec(ctx, `INSERT INTO identity.teams (id, name) VALUES ($1::uuid, 'Runner access team')`, teamID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, '018f3b2c-7a10-7c4a-8e11-555555555551'::uuid)`, teamID); err != nil {
		t.Fatal(err)
	}
	memberAllow := []string{
		"task:create", "task:view", "task:edit", "task:share", "task:delete",
		"chat:create", "chat:view", "chat:edit", "chat:share", "chat:delete",
		"folder:create", "folder:view", "folder:edit", "folder:share", "folder:delete",
		"automation:create", "automation:view", "automation:edit", "automation:share", "automation:delete",
		"agent:create", "agent:view", "agent:edit", "agent:share", "agent:delete",
		"artifact:create", "artifact:view", "artifact:edit", "artifact:share", "artifact:delete",
	}
	adminAllow := append(slices.Clone(memberAllow), "members:manage", "teams:manage", "roles:manage", "settings:manage", "connectors:manage", "audit:view", "usage:view")
	viewerAllow := []string{"task:view", "chat:view", "folder:view", "automation:view", "agent:view", "artifact:view"}
	for _, test := range []struct {
		id     string
		active bool
		allow  []string
		teams  []string
	}{
		{"018f3b2c-7a10-7c4a-8e11-555555555551", true, memberAllow, []string{teamID}},
		{"018f3b2c-7a10-7c4a-8e11-555555555552", true, adminAllow, nil},
		{"018f3b2c-7a10-7c4a-8e11-555555555553", true, viewerAllow, nil},
		{"018f3b2c-7a10-7c4a-8e11-555555555554", false, nil, nil},
		{"018f3b2c-7a10-7c4a-8e11-555555555555", false, nil, nil},
	} {
		var active bool
		var allow, teams []string
		if err := runner.QueryRow(ctx, `SELECT active, allow, teams::text[] FROM identity.runner_access($1::uuid)`, test.id).Scan(&active, &allow, &teams); err != nil {
			t.Fatalf("runner_access(%s): %v", test.id, err)
		}
		if active != test.active || !slices.Equal(allow, test.allow) || !slices.Equal(teams, test.teams) {
			t.Errorf("runner_access(%s) = active:%t allow:%v teams:%v", test.id, active, allow, teams)
		}
	}
	if err := runner.QueryRow(ctx, `SELECT active FROM identity.runner_access('018f3b2c-7a10-7c4a-8e11-555555555599'::uuid)`).Scan(new(bool)); err == nil || pgx.ErrNoRows != err {
		t.Fatalf("missing runner_access row = %v, want pgx.ErrNoRows", err)
	}
	// The runner has gateway USAGE for task_ledger_totals only; the two
	// PUBLIC gateway functions answer false for it.
	var serving, dispatching bool
	if err := runner.QueryRow(ctx, `SELECT gateway.serving(), gateway.dispatching()`).Scan(&serving, &dispatching); err != nil || serving || dispatching {
		t.Fatalf("runner serving=%t dispatching=%t err=%v, want false, false", serving, dispatching, err)
	}
	for _, role := range []string{"upmo_app", "upmo_gateway", "upmo_sandbox", "upmo_runner"} {
		var canRun bool
		if err := owner.QueryRow(ctx, `SELECT has_function_privilege($1, 'gateway.task_ledger_totals(uuid, uuid)', 'EXECUTE')`, role).Scan(&canRun); err != nil || canRun != (role == "upmo_runner") {
			t.Errorf("%s EXECUTE gateway.task_ledger_totals = %t err=%v", role, canRun, err)
		}
		for _, fn := range []string{"gateway.start_embedding_reindex(uuid, text)", "gateway.embedding_reindex_size()", "knowledge.finish_enrichment(uuid, uuid)"} {
			if err := owner.QueryRow(ctx, `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&canRun); err != nil || canRun != (role == "upmo_app") {
				t.Errorf("%s EXECUTE %s = %t err=%v", role, fn, canRun, err)
			}
		}
		if err := owner.QueryRow(ctx, `SELECT has_function_privilege($1, 'gateway.spend_open(uuid)', 'EXECUTE')`, role).Scan(&canRun); err != nil || canRun != (role == "upmo_runner") {
			t.Errorf("%s EXECUTE gateway.spend_open = %t err=%v", role, canRun, err)
		}
	}
	var openPublic, openDefiner bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('public', p.oid, 'EXECUTE'), p.prosecdef
		FROM pg_catalog.pg_proc AS p
		WHERE p.oid = 'gateway.spend_open(uuid)'::regprocedure`).Scan(&openPublic, &openDefiner); err != nil || openPublic || !openDefiner {
		t.Errorf("gateway.spend_open public=%t definer=%t err=%v, want false, true", openPublic, openDefiner, err)
	}
	var super, bypass bool
	if err := owner.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'upmo_runner'`).Scan(&super, &bypass); err != nil || super || bypass {
		t.Fatalf("upmo_runner rolsuper=%t rolbypassrls=%t %v", super, bypass, err)
	}
	// upmo_app still may not write the runner columns.
	app := pgtest.AppLogin(t, owner)
	if _, err := app.Exec(ctx, `UPDATE tasks.tasks SET spent = 1`); pgCode(err) != "42501" {
		t.Fatalf("app UPDATE tasks.tasks.spent = %v, want 42501", err)
	}
	if _, err := app.Exec(ctx, `SELECT snoozes FROM tasks.runs WHERE false`); pgCode(err) != "42501" {
		t.Fatalf("app SELECT tasks.runs.snoozes = %v, want 42501", err)
	}
}

// TestSandboxGrantMap pins upmo_sandbox's privileges: no table or column
// privilege anywhere in the upmo schemas, and EXECUTE granted on exactly the
// two gateway definers sandboxd calls.
func TestSandboxGrantMap(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	schemas := []string{
		"audit", "identity", "memory", "knowledge", "tasks", "chat",
		"decisions", "artifacts", "runtime", "gateway", "notices", "platform", "agents", "worker",
	}
	got := grantMap(t, owner, "upmo_sandbox", schemas)
	want := map[string]rolePrivs{}
	for tbl := range got {
		want[tbl] = rolePrivs{}
	}
	compareGrantMap(t, "upmo_sandbox", got, want)

	rows, err := owner.Query(ctx, `
		SELECT n.nspname || '.' || p.proname
		FROM pg_proc AS p
		JOIN pg_namespace AS n ON n.oid = p.pronamespace
		CROSS JOIN LATERAL aclexplode(p.proacl) AS a
		WHERE n.nspname = ANY($1)
		  AND a.grantee = 'upmo_sandbox'::regrole
		  AND a.privilege_type = 'EXECUTE'
		ORDER BY 1`, schemas)
	if err != nil {
		t.Fatal(err)
	}
	var funcs []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		funcs = append(funcs, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if wantFuncs := []string{"gateway.attach_sandbox_credential", "gateway.bind_sandbox_credential", "gateway.credential_for_sandbox"}; !slices.Equal(funcs, wantFuncs) {
		t.Fatalf("upmo_sandbox EXECUTE = %v, want %v", funcs, wantFuncs)
	}
	for _, role := range []struct {
		name string
		want bool
	}{{"upmo_sandbox", true}, {"upmo_app", false}, {"upmo_gateway", false}, {"upmo_runner", false}} {
		var got bool
		if err := owner.QueryRow(ctx, `SELECT has_function_privilege($1::name, 'gateway.bind_sandbox_credential(text, text, bytea)', 'EXECUTE')`, role.name).Scan(&got); err != nil || got != role.want {
			t.Errorf("%s bind EXECUTE = %t, %v; want %t", role.name, got, err, role.want)
		}
	}
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}
