package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
)

// ConnectorGrants serves per-user connector grants.
type ConnectorGrants struct {
	Grants   app.ConnectorGrants
	Sessions app.Service
	// Pass decides step-up for putting or deleting a grant.
	Pass app.Passkeys
}

// Mount registers the grant routes. They require a session cookie.
func (h ConnectorGrants) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/connector-grants", h.list)
	mux.HandleFunc("PUT /api/connector-grants/{connector}", h.put)
	mux.HandleFunc("DELETE /api/connector-grants/{connector}", h.remove)
	mux.HandleFunc("GET /api/connectors/{connector}/rules", h.rules)
	mux.HandleFunc("PUT /api/connectors/{connector}/rules", h.saveRules)
}

func (h ConnectorGrants) list(w http.ResponseWriter, r *http.Request) {
	session, ok := h.session(w, r)
	if !ok {
		return
	}
	rows, err := h.Grants.List(r.Context(), session.UserID)
	if errors.Is(err, domain.ErrGrantRefused) {
		writeGrantError(w, err)
		return
	}
	if err != nil {
		http.Error(w, "connector grants", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		ids := row.Resources
		if ids == nil {
			ids = []string{}
		}
		out = append(out, map[string]any{
			"connector":      row.Connector,
			"resource_scope": string(row.Scope),
			"resource_ids":   ids,
			"changes":        string(row.Changes),
			"scope":          "own",
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h ConnectorGrants) put(w http.ResponseWriter, r *http.Request) {
	session, ok := h.session(w, r)
	if !ok || !allowStepUp(w, r, h.Pass, session) {
		return
	}
	var body struct {
		ResourceScope string   `json:"resource_scope"`
		ResourceIDs   []string `json:"resource_ids"`
		Changes       string   `json:"changes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeRaw(w, http.StatusBadRequest, memberError("choose all or only these"))
		return
	}
	connector := r.PathValue("connector")
	edit, ok := ifMatchStar(r)
	if !ok {
		// Bad input stays 400 whatever If-Match says.
		if _, err := domain.ParseConnectorGrant(connector, body.ResourceScope, body.ResourceIDs, body.Changes); err != nil {
			writeGrantError(w, err)
			return
		}
		writeGrantError(w, domain.ErrGrantMissing)
		return
	}
	grant, err := h.Grants.Put(r.Context(), session.TokenHash, connector, body.ResourceScope, body.ResourceIDs, body.Changes, edit)
	if err != nil {
		writeGrantError(w, err)
		return
	}
	ids := grant.Resources
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connector":      grant.Connector,
		"resource_scope": string(grant.Scope),
		"resource_ids":   ids,
		"changes":        string(grant.Changes),
		"scope":          "own",
	})
}

func (h ConnectorGrants) rules(w http.ResponseWriter, r *http.Request) {
	session, ok := h.session(w, r)
	if !ok {
		return
	}
	grant, err := h.Grants.Rules(r.Context(), session.UserID, r.PathValue("connector"))
	if err != nil {
		writeRulesError(w, err)
		return
	}
	writeRules(w, grant.Reads, grant.Changes)
}

func (h ConnectorGrants) saveRules(w http.ResponseWriter, r *http.Request) {
	session, ok := h.session(w, r)
	if !ok || !allowStepUp(w, r, h.Pass, session) {
		return
	}
	// Pointers tell a rule not sent, which stays as stored, from an empty one.
	var body struct {
		Read   *string `json:"read"`
		Change *string `json:"change"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeRulesError(w, domain.ErrChanges)
		return
	}
	reads, changes, err := h.Grants.SaveRules(r.Context(), session.TokenHash, r.PathValue("connector"), body.Read, body.Change)
	if err != nil {
		writeRulesError(w, err)
		return
	}
	writeRules(w, reads, changes)
}

// writeRules answers a grant's rules. Delete is never stored: it always asks.
func writeRules(w http.ResponseWriter, reads, changes domain.ChangePolicy) {
	writeJSON(w, http.StatusOK, map[string]string{
		"read":   string(reads),
		"change": string(changes),
		"delete": string(domain.ChangesAsk),
	})
}

// writeRulesError is writeGrantError, except that a missing grant is 404 on
// the rules routes.
func writeRulesError(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrGrantMissing) {
		writeRaw(w, http.StatusNotFound, memberError("connector not added"))
		return
	}
	writeGrantError(w, err)
}

// ifMatchStar reads the PUT mode: no If-Match is a create, exactly one
// If-Match: * is an edit. Any other value is not ok: no ETags are issued, so
// no tag can match.
func ifMatchStar(r *http.Request) (edit, ok bool) {
	values := r.Header.Values("If-Match")
	switch {
	case len(values) == 0:
		return false, true
	case len(values) == 1 && values[0] == "*":
		return true, true
	default:
		return false, false
	}
}

func (h ConnectorGrants) remove(w http.ResponseWriter, r *http.Request) {
	session, ok := h.session(w, r)
	if !ok || !allowStepUp(w, r, h.Pass, session) {
		return
	}
	if err := h.Grants.Remove(r.Context(), session.TokenHash, r.PathValue("connector")); err != nil {
		writeGrantError(w, err)
		return
	}
	noContent(w)
}

func (h ConnectorGrants) session(w http.ResponseWriter, r *http.Request) (app.Session, bool) {
	if !allowPerson(w, r) {
		return app.Session{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	cookie, err := r.Cookie(CookieName)
	if err != nil {
		writeRaw(w, http.StatusUnauthorized, unauthorized)
		return app.Session{}, false
	}
	session, err := h.Sessions.Lookup(r.Context(), cookie.Value)
	if err != nil {
		ClearCookie(w)
		writeRaw(w, http.StatusUnauthorized, unauthorized)
		return app.Session{}, false
	}
	markActor(r, session)
	return session, true
}

func writeGrantError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrConnector):
		writeRaw(w, http.StatusBadRequest, memberError("unknown connector"))
	case errors.Is(err, domain.ErrResourceScope):
		writeRaw(w, http.StatusBadRequest, memberError("choose all or only these"))
	case errors.Is(err, domain.ErrChanges):
		writeRaw(w, http.StatusBadRequest, memberError("choose allow, ask or block"))
	case errors.Is(err, domain.ErrGrantExists):
		writeRaw(w, http.StatusConflict, memberError("connector already added"))
	case errors.Is(err, domain.ErrGrantMissing):
		writeRaw(w, http.StatusPreconditionFailed, memberError("connector not added"))
	case errors.Is(err, domain.ErrGrantRefused):
		writeRaw(w, http.StatusForbidden, memberError("connector grant refused"))
	default:
		http.Error(w, "connector grants", http.StatusInternalServerError)
	}
}
