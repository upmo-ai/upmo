//go:build integration

package identity_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/domain"
)

// UPM-219: the read and change rule of a person's own connector grant, on
// GET and PUT /api/connectors/{connector}/rules.

const (
	rulesPath       = "/api/connectors/github/rules"
	rulesAllowAsk   = "{\"change\":\"ask\",\"delete\":\"ask\",\"read\":\"allow\"}\n"
	choosePolicy    = "{\"error\":\"choose allow, ask or block\"}\n"
	unknownSlug     = "{\"error\":\"unknown connector\"}\n"
	rulesAskBlock   = `{"read":"ask","change":"block"}`
	grantAllAsk     = `{"resource_scope":"all","resource_ids":[],"changes":"ask"}`
	grantSetPending = `SELECT count(*) FROM audit.pending WHERE action = 'connector_grant.set'`
)

// rulesAnswer is the rules body for this read and change rule.
func rulesAnswer(read, change string) string {
	return `{"change":"` + change + `","delete":"ask","read":"` + read + `"}` + "\n"
}

// storedRules is a person's saved rules for connector as the owner reads
// them, "reads changes", or "" for no grant.
func storedRules(t *testing.T, ctx context.Context, owner *pgxpool.Pool, user domain.UserID, connector string) string {
	t.Helper()
	var out string
	if err := owner.QueryRow(ctx, `
		SELECT coalesce((SELECT reads || ' ' || changes
		FROM identity.connector_grants WHERE user_id = $1 AND connector = $2), '')`, user, connector).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// grantSets counts the connector_grant.set events waiting to be sealed.
func grantSets(t *testing.T, ctx context.Context, owner *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := owner.QueryRow(ctx, grantSetPending).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// addGithub creates the person's github grant with changes ask.
func (r *stepUpRig) addGithub(t *testing.T, cookie string) {
	t.Helper()
	if rec := call(r.mux, http.MethodPut, "/api/connector-grants/github", cookie, []byte(grantAllAsk)); rec.Code != http.StatusOK {
		t.Fatalf("create github = %d %s", rec.Code, rec.Body.String())
	}
}

// 1.a, 1.b and 3.c: every role reads and saves only its own rules.
func TestConnectorRulesPerRole(t *testing.T) {
	r := newStepUpRig(t)
	if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.roles (name, permissions) VALUES ('Manager', ARRAY['members:manage', 'settings:manage'])`); err != nil {
		t.Fatal(err)
	}
	r.stepUp(t)
	type person struct {
		role, read, change string
		user               domain.UserID
		cookie             string
	}
	people := []*person{
		{role: "owner", read: "allow", change: "ask", user: r.ada, cookie: r.cookie},
		{role: "viewer", read: "ask", change: "allow"},
		{role: "member", read: "block", change: "ask"},
		{role: "manager", read: "ask", change: "block"},
		{role: "admin", read: "block", change: "block"},
	}
	names := map[string]string{"viewer": "Viewer", "member": "Member", "manager": "Manager", "admin": "Admin"}
	for _, p := range people {
		if p.role != "owner" {
			p.user, p.cookie = r.grantPerson(t, names[p.role], p.role+"@example.com", names[p.role])
		}
	}
	want := map[domain.UserID]string{}
	others := func(t *testing.T, self *person, step string) {
		t.Helper()
		for _, other := range people {
			if other == self {
				continue
			}
			if got := storedRules(t, r.ctx, r.owner, other.user, "github"); got != want[other.user] {
				t.Fatalf("%s %s: %s rules = %q, want %q", self.role, step, other.role, got, want[other.user])
			}
		}
	}

	for _, p := range people {
		r.addGithub(t, p.cookie)
		want[p.user] = "allow ask"
		if got := call(r.mux, http.MethodGet, rulesPath, p.cookie, nil); got.Code != http.StatusOK || got.Body.String() != rulesAllowAsk {
			t.Fatalf("%s GET after create = %d %q, want 200 %q", p.role, got.Code, got.Body.String(), rulesAllowAsk)
		}
	}
	for _, p := range people {
		saved := call(r.mux, http.MethodPut, rulesPath, p.cookie, []byte(`{"read":"`+p.read+`","change":"`+p.change+`"}`))
		if body := rulesAnswer(p.read, p.change); saved.Code != http.StatusOK || saved.Body.String() != body {
			t.Fatalf("%s seed PUT = %d %q, want 200 %q", p.role, saved.Code, saved.Body.String(), body)
		}
		want[p.user] = p.read + " " + p.change
		others(t, p, "seed")
	}
	for _, p := range people {
		if got := call(r.mux, http.MethodGet, rulesPath, p.cookie, nil); got.Code != http.StatusOK || got.Body.String() != rulesAnswer(p.read, p.change) {
			t.Fatalf("%s GET = %d %q, want 200 %q", p.role, got.Code, got.Body.String(), rulesAnswer(p.read, p.change))
		}
	}
	for _, p := range people {
		t.Run(p.role, func(t *testing.T) {
			saved := call(r.mux, http.MethodPut, rulesPath, p.cookie, []byte(rulesAskBlock))
			if body := rulesAnswer("ask", "block"); saved.Code != http.StatusOK || saved.Body.String() != body {
				t.Fatalf("PUT = %d %q, want 200 %q", saved.Code, saved.Body.String(), body)
			}
			want[p.user] = "ask block"
			if got := storedRules(t, r.ctx, r.owner, p.user, "github"); got != "ask block" {
				t.Fatalf("own rules = %q, want ask block", got)
			}
			others(t, p, "PUT")
		})
	}

	// 3.c: a delete rule in the body is ignored; delete always asks.
	owner := people[0]
	saved := call(r.mux, http.MethodPut, rulesPath, owner.cookie, []byte(`{"read":"ask","change":"ask","delete":"allow"}`))
	if body := rulesAnswer("ask", "ask"); saved.Code != http.StatusOK || saved.Body.String() != body {
		t.Fatalf("PUT with delete allow = %d %q, want 200 %q", saved.Code, saved.Body.String(), body)
	}
	want[owner.user] = "ask ask"
	if got := storedRules(t, r.ctx, r.owner, owner.user, "github"); got != "ask ask" {
		t.Fatalf("owner rules = %q, want ask ask", got)
	}
	others(t, owner, "PUT with delete allow")
}

// 1.c: Bob reaches no rules of Ada's grant.
func TestConnectorRulesCrossPerson(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	r.addGithub(t, r.cookie)
	bob, bobCookie := r.grantPerson(t, "Member", "bob@example.com", "Bob")
	if got := call(r.mux, http.MethodGet, rulesPath, bobCookie, nil); got.Code != http.StatusNotFound || got.Body.String() != grantNotAdded {
		t.Fatalf("Bob GET = %d %q, want 404 %q", got.Code, got.Body.String(), grantNotAdded)
	}
	if got := call(r.mux, http.MethodPut, rulesPath, bobCookie, []byte(rulesAskBlock)); got.Code != http.StatusNotFound || got.Body.String() != grantNotAdded {
		t.Fatalf("Bob PUT = %d %q, want 404 %q", got.Code, got.Body.String(), grantNotAdded)
	}
	if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
		t.Fatalf("Ada's rules = %q, want allow ask", got)
	}
	if got := storedRules(t, r.ctx, r.owner, bob, "github"); got != "" {
		t.Fatalf("Bob's rules = %q, want none", got)
	}
}

// 2.a: with member connectors off, only a person who manages settings saves
// rules. Everyone still reads their own.
func TestConnectorRulesSwitch(t *testing.T) {
	r := newStepUpRig(t)
	if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.roles (name, permissions) VALUES
		('Connector desk', ARRAY['connectors:manage']), ('Manager', ARRAY['members:manage', 'settings:manage'])`); err != nil {
		t.Fatal(err)
	}
	type person struct {
		role    string
		allowed bool
		user    domain.UserID
		cookie  string
	}
	people := []*person{
		{role: "Viewer"}, {role: "Member"}, {role: "Connector desk"},
		{role: "Manager", allowed: true}, {role: "Admin", allowed: true},
	}
	for i, p := range people {
		p.user, p.cookie = r.grantPerson(t, p.role, "p"+string(rune('a'+i))+"@example.com", p.role)
		if _, err := r.owner.Exec(r.ctx, adaGithubGrant, p.user); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.owner.Exec(r.ctx, `UPDATE identity.workspace SET allow_member_connectors = false WHERE id`); err != nil {
		t.Fatal(err)
	}
	for _, p := range people {
		if got := call(r.mux, http.MethodGet, rulesPath, p.cookie, nil); got.Code != http.StatusOK || got.Body.String() != rulesAllowAsk {
			t.Errorf("off, %s GET = %d %q, want 200 %q", p.role, got.Code, got.Body.String(), rulesAllowAsk)
		}
		saved := call(r.mux, http.MethodPut, rulesPath, p.cookie, []byte(rulesAskBlock))
		if !p.allowed {
			if saved.Code != http.StatusForbidden || saved.Body.String() != grantRefused {
				t.Errorf("off, %s PUT = %d %q, want 403 %q", p.role, saved.Code, saved.Body.String(), grantRefused)
			}
			if got := storedRules(t, r.ctx, r.owner, p.user, "github"); got != "allow ask" {
				t.Errorf("off, %s rules = %q, want allow ask", p.role, got)
			}
			continue
		}
		if body := rulesAnswer("ask", "block"); saved.Code != http.StatusOK || saved.Body.String() != body {
			t.Errorf("off, %s PUT = %d %q, want 200 %q", p.role, saved.Code, saved.Body.String(), body)
		}
		if got := storedRules(t, r.ctx, r.owner, p.user, "github"); got != "ask block" {
			t.Errorf("off, %s rules = %q, want ask block", p.role, got)
		}
	}
}

// 3.a and 3.b: an empty, unknown or missing policy, or a bad slug, is 400
// and writes nothing.
func TestConnectorRulesRefusesBadPolicy(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	r.addGithub(t, r.cookie)
	before := grantSets(t, r.ctx, r.owner)
	for _, body := range []string{
		`{"read":"","change":"ask"}`,
		`{"read":"ask","change":""}`,
		`{}`,
		`{"delete":"ask"}`,
		`{"read":null,"change":null}`,
		`{"read":"deny","change":"ask"}`,
		`{"read":"ASK","change":"ask"}`,
		`{"read":" ask","change":"ask"}`,
		`read=ask`,
	} {
		if got := call(r.mux, http.MethodPut, rulesPath, r.cookie, []byte(body)); got.Code != http.StatusBadRequest || got.Body.String() != choosePolicy {
			t.Errorf("PUT %s = %d %q, want 400 %q", body, got.Code, got.Body.String(), choosePolicy)
		}
		if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
			t.Fatalf("rules after PUT %s = %q, want allow ask", body, got)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		if got := call(r.mux, method, "/api/connectors/GitHub/rules", r.cookie, []byte(rulesAskBlock)); got.Code != http.StatusBadRequest || got.Body.String() != unknownSlug {
			t.Errorf("%s GitHub = %d %q, want 400 %q", method, got.Code, got.Body.String(), unknownSlug)
		}
	}
	if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
		t.Fatalf("rules = %q, want allow ask", got)
	}
	if got := grantSets(t, r.ctx, r.owner) - before; got != 0 {
		t.Fatalf("connector_grant.set events = %d, want 0", got)
	}
}

// 3.e and 3.f: a rule not sent stays as stored, even when a grant edit
// changed it after the dialog read it.
func TestConnectorRulesPartialSave(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	r.addGithub(t, r.cookie)
	put := func(body, read, change string) {
		t.Helper()
		saved := call(r.mux, http.MethodPut, rulesPath, r.cookie, []byte(body))
		if want := rulesAnswer(read, change); saved.Code != http.StatusOK || saved.Body.String() != want {
			t.Fatalf("PUT %s = %d %q, want 200 %q", body, saved.Code, saved.Body.String(), want)
		}
		if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != read+" "+change {
			t.Fatalf("rules after PUT %s = %q, want %s %s", body, got, read, change)
		}
	}
	put(rulesAskBlock, "ask", "block")
	put(`{"read":"allow"}`, "allow", "block")
	put(`{"change":"ask"}`, "allow", "ask")

	edit := func(changes string) {
		t.Helper()
		body := `{"resource_scope":"all","resource_ids":[],"changes":"` + changes + `"}`
		if rec := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(body), "*"); rec.Code != http.StatusOK {
			t.Fatalf("grant edit %s = %d %s", changes, rec.Code, rec.Body.String())
		}
	}
	edit("allow")
	if got := call(r.mux, http.MethodGet, rulesPath, r.cookie, nil); got.Code != http.StatusOK || got.Body.String() != rulesAnswer("allow", "allow") {
		t.Fatalf("GET = %d %q, want 200 %q", got.Code, got.Body.String(), rulesAnswer("allow", "allow"))
	}
	edit("block")
	put(`{"read":"ask"}`, "ask", "block")
}

// 4.a: no grant, no rules, and no event.
func TestConnectorRulesMissingGrant(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	before := grantSets(t, r.ctx, r.owner)
	if got := call(r.mux, http.MethodGet, rulesPath, r.cookie, nil); got.Code != http.StatusNotFound || got.Body.String() != grantNotAdded {
		t.Fatalf("GET = %d %q, want 404 %q", got.Code, got.Body.String(), grantNotAdded)
	}
	if got := call(r.mux, http.MethodPut, rulesPath, r.cookie, []byte(rulesAskBlock)); got.Code != http.StatusNotFound || got.Body.String() != grantNotAdded {
		t.Fatalf("PUT = %d %q, want 404 %q", got.Code, got.Body.String(), grantNotAdded)
	}
	if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "" {
		t.Fatalf("rules = %q, want none", got)
	}
	if got := grantSets(t, r.ctx, r.owner) - before; got != 0 {
		t.Fatalf("connector_grant.set events = %d, want 0", got)
	}
}

// 5.a: the rules need a session cookie; a bearer is refused first.
func TestConnectorRulesSession(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	r.addGithub(t, r.cookie)
	send := func(method string, header func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, rulesPath, bytes.NewReader([]byte(rulesAskBlock)))
		req.RemoteAddr = "198.51.100.9:1000"
		header(req)
		rec := httptest.NewRecorder()
		r.mux.ServeHTTP(rec, req)
		return rec
	}
	noStore := func(label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s Cache-Control = %q, want no-store", label, got)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		none := send(method, func(*http.Request) {})
		if none.Code != http.StatusUnauthorized || none.Body.String() != "{\"error\":\"unauthorized\"}\n" {
			t.Errorf("%s with no cookie = %d %q, want 401 unauthorized", method, none.Code, none.Body.String())
		}
		noStore(method+" with no cookie", none)
		bearer := send(method, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer upmo_secret")
			req.AddCookie(&http.Cookie{Name: httpapi.CookieName, Value: r.cookie})
		})
		if bearer.Code != http.StatusForbidden || bearer.Body.String() != "{\"error\":\"needs a signed-in person\"}\n" {
			t.Errorf("%s with a bearer = %d %q, want 403 needs a signed-in person", method, bearer.Code, bearer.Body.String())
		}
	}
	if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
		t.Fatalf("rules = %q, want allow ask", got)
	}
	read := call(r.mux, http.MethodGet, rulesPath, r.cookie, nil)
	noStore("GET", read)
	saved := call(r.mux, http.MethodPut, rulesPath, r.cookie, []byte(rulesAskBlock))
	if saved.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", saved.Code, saved.Body.String())
	}
	noStore("PUT", saved)
	noStore("GET slack", call(r.mux, http.MethodGet, "/api/connectors/slack/rules", r.cookie, nil))
}

// 6.a: a grant edit keeps the read rule; delete then create starts at allow.
func TestConnectorRulesSurviveGrantEdit(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	r.addGithub(t, r.cookie)
	if saved := call(r.mux, http.MethodPut, rulesPath, r.cookie, []byte(`{"read":"ask"}`)); saved.Code != http.StatusOK || saved.Body.String() != rulesAnswer("ask", "ask") {
		t.Fatalf("PUT = %d %q, want 200 %q", saved.Code, saved.Body.String(), rulesAnswer("ask", "ask"))
	}
	if rec := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(`{"resource_scope":"all","resource_ids":[],"changes":"allow"}`), "*"); rec.Code != http.StatusOK {
		t.Fatalf("grant edit = %d %s", rec.Code, rec.Body.String())
	}
	if got := call(r.mux, http.MethodGet, rulesPath, r.cookie, nil); got.Code != http.StatusOK || got.Body.String() != rulesAnswer("ask", "allow") {
		t.Fatalf("GET after edit = %d %q, want 200 %q", got.Code, got.Body.String(), rulesAnswer("ask", "allow"))
	}
	if rec := call(r.mux, http.MethodDelete, "/api/connector-grants/github", r.cookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	r.addGithub(t, r.cookie)
	if got := call(r.mux, http.MethodGet, rulesPath, r.cookie, nil); got.Code != http.StatusOK || got.Body.String() != rulesAllowAsk {
		t.Fatalf("GET after delete and create = %d %q, want 200 %q", got.Code, got.Body.String(), rulesAllowAsk)
	}
	if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
		t.Fatalf("rules after delete and create = %q, want allow ask", got)
	}
}
