package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// Store reads routing rows. It does not resolve secrets.
type Store struct {
	Pool *pgxpool.Pool
	// Now pins hold created_at in integration tests; when nil Postgres defaults apply.
	Now func() time.Time
}

var (
	_ app.Teams              = Store{}
	_ app.UserRoutes         = Store{}
	_ app.IDRoutes           = Store{}
	_ app.ChatAccounts       = Store{}
	_ app.WorkspaceEmbedding = Store{}
	_ app.ReindexEmbedding   = Store{}
)

// TestEmbeddingLink reads a candidate embedding account without requiring it
// to be listed. The caller has already supplied the person for key access.
func (s Store) TestEmbeddingLink(ctx context.Context, accountID, model string) (domain.Link, error) {
	var link domain.Link
	err := s.Pool.QueryRow(ctx, `
		SELECT a.id::text, COALESCE(NULLIF(a.provider, ''), a.adapter), a.adapter,
		       a.credential_ref, a.plan_kind, NOT a.enabled, a.house, a.base_url,
		       `+accountReach("a")+`, $2
		FROM gateway.provider_accounts AS a
		WHERE a.id = $1::uuid AND a.enabled AND (a.house OR a.visibility = 'everyone')
		  AND NOT EXISTS (
		    SELECT 1 FROM gateway.provider_models AS pm
		    WHERE pm.account_id = a.id AND pm.model = $2 AND pm.retired
		  )`, accountID, model).Scan(
		&link.Account.ID, &link.Account.Provider, &link.Account.Adapter, &link.Account.CredentialRef,
		&link.Account.PlanKind, &link.Account.Disabled, &link.Account.House, &link.Account.BaseURL,
		&link.Account.OwnerUserID, &link.Account.Visibility, &link.Account.TeamIDs, &link.Model,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Link{}, domain.ErrEmbeddingAccount
	}
	return link, err
}

// EmbeddingLink reads the workspace setting and only returns an account that
// remains enabled, house or shared with everyone, and has not retired it.
func (s Store) EmbeddingLink(ctx context.Context) (domain.Link, error) {
	var link domain.Link
	err := s.Pool.QueryRow(ctx, `
		SELECT a.id::text, COALESCE(NULLIF(a.provider, ''), a.adapter), a.adapter,
		       a.credential_ref, a.plan_kind, NOT a.enabled, a.house, a.base_url,
		       `+accountReach("a")+`, setting.model
		FROM identity.embedding_model() AS setting
		JOIN gateway.provider_accounts AS a ON a.id = setting.account_id
		WHERE setting.account_id IS NOT NULL
		  AND setting.model <> ''
		  AND a.enabled
		  AND (a.house OR a.visibility = 'everyone')
		  AND NOT EXISTS (
		    SELECT 1 FROM gateway.provider_models AS pm
		    WHERE pm.account_id = a.id AND pm.model = setting.model AND pm.retired
		  )`).Scan(
		&link.Account.ID, &link.Account.Provider, &link.Account.Adapter, &link.Account.CredentialRef,
		&link.Account.PlanKind, &link.Account.Disabled, &link.Account.House, &link.Account.BaseURL,
		&link.Account.OwnerUserID, &link.Account.Visibility, &link.Account.TeamIDs, &link.Model,
	)
	if err == nil {
		return link, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Link{}, err
	}
	var model string
	if err := s.Pool.QueryRow(ctx, `SELECT model FROM identity.embedding_model()`).Scan(&model); err != nil {
		return domain.Link{}, err
	}
	if model == "" {
		return domain.Link{}, domain.ErrNoEmbeddingModel
	}
	return domain.Link{}, domain.ErrEmbeddingAccount
}

// ReindexLink reads the running reindex target and applies the same usable
// account checks as the workspace embedding setting.
func (s Store) ReindexLink(ctx context.Context) (domain.Link, error) {
	var link domain.Link
	err := s.Pool.QueryRow(ctx, `
		SELECT a.id::text, COALESCE(NULLIF(a.provider, ''), a.adapter), a.adapter,
		       a.credential_ref, a.plan_kind, NOT a.enabled, a.house, a.base_url,
		       `+accountReach("a")+`, reindex.model
		FROM gateway.embedding_reindex AS reindex
		JOIN gateway.provider_accounts AS a ON a.id = reindex.account_id
		WHERE reindex.id AND reindex.state = 'running'
		  AND a.enabled
		  AND (a.house OR a.visibility = 'everyone')
		  AND NOT EXISTS (
		    SELECT 1 FROM gateway.provider_models AS pm
		    WHERE pm.account_id = a.id AND pm.model = reindex.model AND pm.retired
		  )`).Scan(
		&link.Account.ID, &link.Account.Provider, &link.Account.Adapter, &link.Account.CredentialRef,
		&link.Account.PlanKind, &link.Account.Disabled, &link.Account.House, &link.Account.BaseURL,
		&link.Account.OwnerUserID, &link.Account.Visibility, &link.Account.TeamIDs, &link.Model,
	)
	if err == nil {
		return link, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Link{}, err
	}
	var running bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gateway.embedding_reindex WHERE id AND state = 'running')`).Scan(&running); err != nil {
		return domain.Link{}, err
	}
	if !running {
		return domain.Link{}, domain.ErrNoReindex
	}
	return domain.Link{}, domain.ErrReindexEmbeddingAccount
}

// accountTeams is the ids of the teams an account is shared with, as text. It
// is empty for a private account and for one shared with everyone.
const accountTeams = `COALESCE((
	SELECT array_agg(tid::text ORDER BY tid)
	FROM unnest(%s.team_ids) AS tid), '{}'::text[])`

// accountReach is the owner, the visibility and the teams. Routing branches
// on visibility and house. The owner is reported for every non-house account.
func accountReach(alias string) string {
	return fmt.Sprintf(`COALESCE(%s.owner_user_id::text, ''), %s.visibility, `+accountTeams, alias, alias, alias)
}

// TeamsOf lists the ids of the teams a person is on, by id, through the
// identity.teams_of definer, which returns team ids and nothing else. The
// caller settles what the person may do with them. A person that is not a
// UUID is on no team.
func (s Store) TeamsOf(ctx context.Context, user string) ([]string, error) {
	return teamsIn(ctx, s.Pool, user)
}

// teamsIn is TeamsOf on q, so a lookup can read the teams in its own
// transaction.
func teamsIn(ctx context.Context, q querier, user string) ([]string, error) {
	if _, err := uuid.Parse(user); err != nil {
		return nil, nil
	}
	out := []string{}
	if err := q.QueryRow(ctx, `SELECT identity.teams_of($1::uuid)::text[]`, user).Scan(&out); err != nil {
		return nil, fmt.Errorf("gateway: teams of a person: %w", err)
	}
	return out, nil
}

// setCaller sets the person and the teams row security reads, for the rest
// of tx only. The teams are the list the Go filter uses, so the rows a role
// with row security sees match the ones the gateway reaches. A team id that
// is not a UUID fails the cast before anything is set.
func setCaller(ctx context.Context, tx pgx.Tx, user string, teams []string) error {
	_, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.teams', $2::uuid[]::text, true)`, user, uuidList(teams))
	return err
}

// ByName loads one shared or installed route and its links in position order.
// It never resolves a user's private route.
func (s Store) ByName(ctx context.Context, name string) (domain.Route, error) {
	var routeID, cap, decision string
	var r domain.Route
	err := s.Pool.QueryRow(ctx, `
		SELECT id::text, name, capability, decision
		FROM gateway.routes
		WHERE name = $1
		  AND (installed OR visibility <> 'private')
		ORDER BY installed DESC, (visibility <> 'private') DESC, id
		LIMIT 1`, name).Scan(&routeID, &r.Name, &cap, &decision)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Route{}, domain.WithRouteError(domain.ErrNoRoute, fmt.Sprintf("gateway: no route %q", name))
		}
		return domain.Route{}, err
	}
	r.Capability = domain.Capability(cap)
	r.Decision = domain.Decision(decision)
	return s.loadRouteLinks(ctx, routeID, r, domain.Principal{})
}

// SharedChatRoute reports whether a chat route of that name is installed or
// shared with everyone, in a transaction the caller already opened. An
// installed route is always everyone. A team or private route never counts:
// a knowledge passage may only reach a route the whole workspace shares.
func SharedChatRoute(ctx context.Context, tx pgx.Tx, name string) (bool, error) {
	var shared bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM gateway.routes WHERE name = $1 AND capability = 'chat' AND visibility = 'everyone')`,
		name).Scan(&shared)
	return shared, err
}

// ByNameFor loads one route by name for the calling principal. System workers
// (who.User == "") only resolve installed or shared routes; user requests
// resolve routes the user can use via identity.can_use, narrowed to who.TeamID
// when set. A private route resolves only while the workspace lets the person
// have one (identity.member_routes_allowed). Source knowledge resolves only an
// installed or everyone route, so a passage never reaches a team's or a
// person's own route, and reads the route and its hops from one snapshot.
func (s Store) ByNameFor(ctx context.Context, name string, who domain.Principal) (domain.Route, error) {
	if who.User == "" {
		return s.ByName(ctx, name)
	}
	var routeID, cap, decision string
	var r domain.Route
	if _, parseErr := uuid.Parse(who.User); parseErr != nil {
		// Synthetic test/debug callers (e.g. chatstream_integration_test using
		// UserID: "u") pass non-UUID user IDs; resolve only installed or
		// everyone routes rather than failing uuid casts.
		err := s.Pool.QueryRow(ctx, `
			SELECT id::text, name, capability, decision
			FROM gateway.routes
			WHERE name = $1
			  AND (installed OR visibility = 'everyone')
			ORDER BY installed DESC, id
			LIMIT 1`, name).Scan(&routeID, &r.Name, &cap, &decision)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Route{}, domain.WithRouteError(domain.ErrNoRoute, fmt.Sprintf("gateway: no route %q", name))
		}
		if err != nil {
			return domain.Route{}, err
		}
		r.Capability = domain.Capability(cap)
		r.Decision = domain.Decision(decision)
		return s.loadRouteLinks(ctx, routeID, r, who)
	}
	// The teams, the caller settings, the route and its hops share one transaction.
	// Read committed, as loadRouteLinks: a route deleted mid-request is not served.
	// Source knowledge reads one snapshot instead, as ByIDFor: a route made
	// private between the two reads never serves its new hops.
	knowledge := who.Source == domain.SourceKnowledge
	opts := pgx.TxOptions{}
	if knowledge {
		opts.IsoLevel = pgx.RepeatableRead
	}
	tx, err := s.Pool.BeginTx(ctx, opts)
	if err != nil {
		return domain.Route{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	teams, err := s.routeTeams(ctx, tx, who)
	if err != nil {
		return domain.Route{}, err
	}
	if err := setCaller(ctx, tx, who.User, teams); err != nil {
		return domain.Route{}, err
	}
	err = tx.QueryRow(ctx, `
		SELECT id::text, name, capability, decision
		FROM gateway.routes
		WHERE name = $1
		  AND (installed OR (identity.can_use($2::uuid, COALESCE($3::uuid[], '{}'), owner_user_id, visibility, team_ids)
		    AND (visibility <> 'private' OR identity.member_routes_allowed())))
		  AND (NOT $4::boolean OR installed OR visibility = 'everyone')
		ORDER BY installed DESC, (visibility <> 'private') DESC, id
		LIMIT 1`, name, who.User, teams, knowledge).Scan(&routeID, &r.Name, &cap, &decision)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Route{}, domain.WithRouteError(domain.ErrNoRoute, fmt.Sprintf("gateway: no route %q", name))
	}
	if err != nil {
		return domain.Route{}, err
	}
	r.Capability = domain.Capability(cap)
	r.Decision = domain.Decision(decision)
	if r, err = s.routeLinksIn(ctx, tx, routeID, r, who, false); err != nil {
		return domain.Route{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Route{}, err
	}
	return r, nil
}

// ByIDFor loads one route by id for a person, who must be a UUID: an
// installed route, or one they can use through identity.can_use, narrowed to
// who.TeamID when set, as ByNameFor does. A missing route and one they may not
// use are both ErrNoRoute; a route with no hop they may use, or none at all,
// is ErrNoLink. A hop counts only while its account lists its model and the
// model is not retired. The route and its hops are read from one snapshot,
// so an edit that lands between the two reads is never half seen.
func (s Store) ByIDFor(ctx context.Context, id string, who domain.Principal) (domain.Route, error) {
	missing := domain.WithRouteError(domain.ErrNoRoute, fmt.Sprintf("gateway: no route %q", id))
	if _, err := uuid.Parse(who.User); err != nil {
		return domain.Route{}, missing
	}
	if _, err := uuid.Parse(id); err != nil {
		return domain.Route{}, missing
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return domain.Route{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	teams, err := s.routeTeams(ctx, tx, who)
	if err != nil {
		return domain.Route{}, err
	}
	if err := setCaller(ctx, tx, who.User, teams); err != nil {
		return domain.Route{}, err
	}
	var routeID, cap, decision string
	var hasLinks bool
	var r domain.Route
	err = tx.QueryRow(ctx, `
		SELECT id::text, name, capability, decision,
			EXISTS (SELECT 1 FROM gateway.route_links AS link WHERE link.route_id = r.id)
		FROM gateway.routes AS r
		WHERE id = $1::uuid
		  AND (installed OR (identity.can_use($2::uuid, COALESCE($3::uuid[], '{}'), owner_user_id, visibility, team_ids)
		    AND (visibility <> 'private' OR identity.member_routes_allowed())))`,
		id, who.User, teams).Scan(&routeID, &r.Name, &cap, &decision, &hasLinks)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Route{}, missing
	}
	if err != nil {
		return domain.Route{}, err
	}
	if !hasLinks {
		return domain.Route{}, domain.WithRouteError(domain.ErrNoLink, fmt.Sprintf("gateway: route %q has no links", r.Name))
	}
	r.Capability = domain.Capability(cap)
	r.Decision = domain.Decision(decision)
	if r, err = s.routeLinksIn(ctx, tx, routeID, r, who, true); err != nil {
		return domain.Route{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Route{}, err
	}
	return r, nil
}

// routeTeams is the teams a person's route lookup may use: who.TeamIDs, else
// the teams they are on (read through q), narrowed to who.TeamID when they
// are on it and to none when they are not.
func (s Store) routeTeams(ctx context.Context, q querier, who domain.Principal) ([]string, error) {
	teams := who.TeamIDs
	if teams == nil {
		var err error
		if teams, err = teamsIn(ctx, q, who.User); err != nil {
			return nil, err
		}
	}
	if who.TeamID != "" {
		if slices.Contains(teams, who.TeamID) {
			teams = []string{who.TeamID}
		} else {
			teams = []string{}
		}
	}
	if teams == nil {
		teams = []string{}
	}
	return teams, nil
}

func (s Store) loadRouteLinks(ctx context.Context, routeID string, r domain.Route, who domain.Principal) (domain.Route, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return domain.Route{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if r, err = s.routeLinksIn(ctx, tx, routeID, r, who, false); err != nil {
		return domain.Route{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Route{}, err
	}
	return r, nil
}

// routeLinksIn loads the hops of route r in tx. A hop whose model its account
// retired is left out; with listed, so is one whose account does not list
// its model at all. For a person, the caller has set them on tx already.
func (s Store) routeLinksIn(ctx context.Context, tx pgx.Tx, routeID string, r domain.Route, who domain.Principal, listed bool) (domain.Route, error) {
	model := `NOT EXISTS (
			SELECT 1 FROM gateway.provider_models AS pm
			WHERE pm.account_id = link.provider_account_id
			  AND pm.model = link.model
			  AND pm.retired
		  )`
	if listed {
		model = `EXISTS (
			SELECT 1 FROM gateway.provider_models AS pm
			WHERE pm.account_id = link.provider_account_id
			  AND pm.model = link.model
			  AND NOT pm.retired
		  )`
	}
	disabled := "NOT account.enabled"
	args := []any{routeID}
	if _, err := uuid.Parse(who.User); err == nil {
		disabled += ` OR (account.visibility = 'private'
			AND account.owner_user_id = $2::uuid
			AND NOT identity.member_providers_allowed())`
		args = append(args, who.User)
	}
	rows, err := tx.Query(ctx, `
		SELECT link.position, link.model, link.weight, link.retry_budget, link.required_capabilities,
			account.id::text, COALESCE(NULLIF(account.provider, ''), account.adapter), account.adapter, account.credential_ref, account.plan_kind, (`+disabled+`), account.house, account.base_url,
			`+accountReach("account")+`
		FROM gateway.route_links AS link
		JOIN gateway.provider_accounts AS account ON account.id = link.provider_account_id
		WHERE link.route_id = $1::uuid
		  AND `+model+`
		ORDER BY link.position`, args...)
	if err != nil {
		return domain.Route{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var link domain.Link
		if err := rows.Scan(
			&link.Position, &link.Model, &link.Weight, &link.RetryBudget, &link.Need,
			&link.Account.ID, &link.Account.Provider, &link.Account.Adapter, &link.Account.CredentialRef,
			&link.Account.PlanKind, &link.Account.Disabled, &link.Account.House, &link.Account.BaseURL, &link.Account.OwnerUserID,
			&link.Account.Visibility, &link.Account.TeamIDs,
		); err != nil {
			return domain.Route{}, err
		}
		r.Links = append(r.Links, link)
	}
	if err := rows.Err(); err != nil {
		return domain.Route{}, err
	}
	if len(r.Links) == 0 {
		var hasAnyLink bool
		err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM gateway.route_links WHERE route_id = $1::uuid)
			FROM gateway.routes WHERE id = $1::uuid`, routeID).Scan(&hasAnyLink)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Route{}, domain.WithRouteError(domain.ErrNoRoute, fmt.Sprintf("gateway: no route %q", r.Name))
		}
		if err != nil {
			return domain.Route{}, err
		}
		if hasAnyLink && who.User != "" {
			return domain.Route{}, domain.WithRouteError(domain.ErrNoLink, fmt.Sprintf("gateway: route %q has no links", r.Name))
		}
	}
	if err := r.Check(); err != nil {
		return domain.Route{}, err
	}
	return r, nil
}

// PinAccount loads the provider account a pin names. It reads as the table
// owner like ByName, so the caller decides whether the person may use the
// account, from the teams it is shared with. ok is false when there is no
// such account, or it does not list the model, as PinProvider requires. The
// person, who is on teams, is set for row security as PinProvider does.
func (s Store) PinAccount(ctx context.Context, user string, teams []string, id, model string) (domain.Account, bool, error) {
	if teams == nil {
		teams = []string{}
	}
	if _, err := uuid.Parse(user); err != nil {
		return domain.Account{}, false, nil
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return domain.Account{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setCaller(ctx, tx, user, teams); err != nil {
		return domain.Account{}, false, err
	}
	var a domain.Account
	err = tx.QueryRow(ctx, `
		SELECT a.id::text, COALESCE(NULLIF(a.provider, ''), a.adapter), a.adapter, a.credential_ref, a.plan_kind, NOT a.enabled, a.house, a.base_url, `+accountReach("a")+`
		FROM gateway.provider_accounts AS a
		WHERE a.id = $1::uuid
		  AND a.enabled
		  AND (a.visibility <> 'private' OR a.owner_user_id <> $3::uuid OR identity.member_providers_allowed())
		  AND EXISTS (SELECT 1 FROM gateway.provider_models AS m WHERE m.account_id = a.id AND m.model = $2 AND NOT m.retired)`, id, model, user).Scan(&a.ID, &a.Provider, &a.Adapter, &a.CredentialRef, &a.PlanKind, &a.Disabled, &a.House, &a.BaseURL, &a.OwnerUserID, &a.Visibility, &a.TeamIDs)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, false, nil
	}
	if err != nil {
		return domain.Account{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Account{}, false, err
	}
	return a, true, nil
}

// PinProvider resolves a provider name and a model for one person, who is on
// teams, as the table owner like PinAccount: their private account of that
// provider that lists the model comes first, then one shared with a team of
// theirs, then one shared with everyone, then a house account, each by name.
// The provider matches without regard to case, and an account with no
// provider label counts as its adapter. ok is false when no account the
// person may use lists the model.
func (s Store) PinProvider(ctx context.Context, user string, teams []string, provider, model string) (domain.Account, bool, error) {
	if teams == nil {
		teams = []string{}
	}
	if _, err := uuid.Parse(user); err != nil {
		return domain.Account{}, false, nil
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return domain.Account{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setCaller(ctx, tx, user, teams); err != nil {
		return domain.Account{}, false, err
	}
	var a domain.Account
	err = tx.QueryRow(ctx, `
		SELECT a.id::text, COALESCE(NULLIF(a.provider, ''), a.adapter), a.adapter, a.credential_ref, a.plan_kind, NOT a.enabled, a.house, a.base_url, `+accountReach("a")+`
		FROM gateway.provider_accounts AS a
		WHERE lower(COALESCE(NULLIF(a.provider, ''), a.adapter)) = lower($2)
		  AND a.enabled
		  AND identity.can_use($1::uuid, COALESCE($4::uuid[], '{}'), a.owner_user_id, a.visibility, a.team_ids)
		  AND (a.visibility <> 'private' OR identity.member_providers_allowed())
		  AND EXISTS (SELECT 1 FROM gateway.provider_models AS m WHERE m.account_id = a.id AND m.model = $3 AND NOT m.retired)
		ORDER BY
			CASE
				WHEN a.visibility = 'private' THEN 0
				WHEN a.visibility = 'team' THEN 1
				WHEN NOT a.house THEN 2
				ELSE 3
			END,
			a.name
		LIMIT 1`, user, provider, model, teams).Scan(&a.ID, &a.Provider, &a.Adapter, &a.CredentialRef, &a.PlanKind, &a.Disabled, &a.House, &a.BaseURL, &a.OwnerUserID, &a.Visibility, &a.TeamIDs)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, false, nil
	}
	if err != nil {
		return domain.Account{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Account{}, false, err
	}
	return a, true, nil
}

// ChatAccounts lists the enabled accounts a person, who is on teams, may chat
// with, as the table owner like PinProvider: own, then team, then everyone,
// then house, each by name. Only accounts whose status may pass a call
// (Connected, Rate limited, Offline) and that list a model are read, each
// with its models and their catalog kinds. A person that is not a UUID has
// none.
// shortcut: reads every candidate account in one query, page it if a workspace ever has thousands of accounts.
func (s Store) ChatAccounts(ctx context.Context, user string, teams []string) ([]domain.Provider, error) {
	if _, err := uuid.Parse(user); err != nil {
		return nil, nil
	}
	if teams == nil {
		teams = []string{}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setCaller(ctx, tx, user, teams); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT a.id::text, COALESCE(NULLIF(a.provider, ''), a.adapter), a.name, a.adapter, a.credential_ref,
		       a.plan_kind, a.base_url, a.status, a.house, `+accountReach("a")+`
		FROM gateway.provider_accounts AS a
		WHERE a.enabled
		  AND a.status IN ('Connected', 'Rate limited', 'Offline')
		  AND identity.can_use($1::uuid, COALESCE($2::uuid[], '{}'), a.owner_user_id, a.visibility, a.team_ids)
		  AND (a.visibility <> 'private' OR identity.member_providers_allowed())
		  AND EXISTS (SELECT 1 FROM gateway.provider_models AS m WHERE m.account_id = a.id AND NOT m.retired)
		ORDER BY
			CASE
				WHEN a.visibility = 'private' THEN 0
				WHEN a.visibility = 'team' THEN 1
				WHEN NOT a.house THEN 2
				ELSE 3
			END,
			a.name`, user, teams)
	if err != nil {
		return nil, err
	}
	var out []domain.Provider
	var ids []string
	for rows.Next() {
		var p domain.Provider
		if err := rows.Scan(&p.ID, &p.Provider, &p.Name, &p.Adapter, &p.CredentialRef, &p.PlanKind, &p.BaseURL, &p.Status, &p.Share.House, &p.OwnerUserID, &p.Share.Visibility, &p.Share.TeamIDs); err != nil {
			rows.Close()
			return nil, err
		}
		p.Enabled = true
		ids = append(ids, p.ID)
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, tx.Commit(ctx)
	}
	entries, err := modelEntriesOf(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].EnabledModels = entries[out[i].ID]
		out[i].Models = modelNames(out[i].EnabledModels)
	}
	// The connection goes back before the catalog read, which takes its own.
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	seen := map[domain.VendorModel]bool{}
	var pairs []domain.VendorModel
	for _, p := range out {
		vendor := domain.PricingVendorFor(p.Adapter, p.BaseURL)
		for _, m := range p.Models {
			k := domain.VendorModel{Vendor: vendor, Model: m}
			if !seen[k] {
				seen[k] = true
				pairs = append(pairs, k)
			}
		}
	}
	kinds, err := s.ModelKinds(ctx, pairs)
	if err != nil {
		return nil, err
	}
	for i := range out {
		vendor := domain.PricingVendorFor(out[i].Adapter, out[i].BaseURL)
		for _, m := range out[i].Models {
			if k, ok := kinds[domain.VendorModel{Vendor: vendor, Model: m}]; ok {
				if out[i].ModelKinds == nil {
					out[i].ModelKinds = map[string]domain.ModelKind{}
				}
				out[i].ModelKinds[m] = k
			}
		}
	}
	return out, nil
}

// Names lists shared and installed route names for the Models endpoint.
func (s Store) Names(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT DISTINCT name
		FROM gateway.routes
		WHERE installed OR visibility <> 'private'
		ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// List returns routes visible to the caller with hops in position order.
// Credential refs stay out; each hop names the account it calls, so the HTTP
// layer can compute what the calling person can use.
func (s Store) List(ctx context.Context) ([]app.ListedRoute, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT r.id::text, r.name, r.capability, r.decision, r.installed, r.visibility,
			l.position, account.adapter, l.model, l.weight, l.retry_budget, account.id::text, l.required_capabilities
		FROM gateway.routes AS r
		LEFT JOIN gateway.route_links AS l ON l.route_id = r.id
		LEFT JOIN gateway.provider_accounts AS account ON account.id = l.provider_account_id
		ORDER BY r.name, r.id, l.position`)
	if err != nil {
		return nil, fmt.Errorf("gateway: list routes: %w", err)
	}
	defer rows.Close()

	out := make([]app.ListedRoute, 0)
	var cur *app.ListedRoute
	for rows.Next() {
		var id, name, capability, decision, visibility string
		var installed bool
		var position *int
		var adapter, model, accountID *string
		var weight, retry *int
		var need []string
		if err := rows.Scan(&id, &name, &capability, &decision, &installed, &visibility, &position, &adapter, &model, &weight, &retry, &accountID, &need); err != nil {
			return nil, fmt.Errorf("gateway: list routes: %w", err)
		}
		if cur == nil || cur.ID != id {
			out = append(out, app.ListedRoute{
				ID:         id,
				Name:       name,
				Capability: capability,
				Decision:   decision,
				Hops:       []app.ListedHop{},
				Installed:  installed,
				Visibility: visibility,
				TeamIDs:    []string{},
				TeamNames:  []string{},
				CanUse:     installed || visibility == domain.VisibilityEveryone,
			})
			cur = &out[len(out)-1]
		}
		if position == nil || adapter == nil || model == nil || weight == nil || retry == nil || accountID == nil {
			continue
		}
		cur.Hops = append(cur.Hops, app.ListedHop{
			Position:             *position,
			Adapter:              *adapter,
			Model:                *model,
			Weight:               *weight,
			Retry:                *retry,
			AccountID:            *accountID,
			RequiredCapabilities: need,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gateway: list routes: %w", err)
	}
	return out, nil
}
