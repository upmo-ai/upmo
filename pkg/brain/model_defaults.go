package brain

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
)

// The sentences the default endpoints answer with. A summary is a chat call,
// so both roles share the model and route sentences.
const (
	msgDefaultShape = "Choose one route or one account and model."
	msgDefaultModel = "You cannot use that model for chat."
	msgDefaultRoute = "You cannot use that route for chat."
)

// chatDefaultStore keeps a person's own default for a role.
type chatDefaultStore interface {
	SetChatDefault(ctx context.Context, access chat.Access, role string, choice chat.PersonalDefault) error
	ClearChatDefault(ctx context.Context, access chat.Access, role string) error
}

// chatDefaults serves PUT and DELETE /api/chat/default (role chat) and
// /api/chat/default/summarize (role summarize): a signed-in person saves or
// clears their own default for the role. The choice must be one they can use
// now, read the way the providers and routes lists read it.
type chatDefaults struct {
	store     chatDefaultStore
	providers gateway.Providers
	routes    gateway.RouteService
	log       *slog.Logger
	role      string
}

func (h chatDefaults) mount(mux *http.ServeMux, session func(http.Handler) http.Handler) {
	chatRole := h
	chatRole.role = "chat"
	summarize := h
	summarize.role = "summarize"
	mux.Handle("PUT /api/chat/default", refuseBearer(session(http.HandlerFunc(chatRole.put))))
	mux.Handle("DELETE /api/chat/default", refuseBearer(session(http.HandlerFunc(chatRole.clear))))
	mux.Handle("PUT /api/chat/default/summarize", refuseBearer(session(http.HandlerFunc(summarize.put))))
	mux.Handle("DELETE /api/chat/default/summarize", refuseBearer(session(http.HandlerFunc(summarize.clear))))
}

func (h chatDefaults) msgClear() string {
	return "Send an empty request to clear the " + h.role + " default."
}

func (h chatDefaults) msgSaveErr() string { return "Could not save your " + h.role + " default." }

func (h chatDefaults) msgClrErr() string { return "Could not clear your " + h.role + " default." }

// refuseBearer turns away a token caller before the session check, with or
// without a cookie: only the person themself sets their default.
func refuseBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Bearer") {
			w.Header().Set("Cache-Control", "no-store")
			httpserver.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "needs a signed-in person"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

type chatDefaultBody struct {
	RouteID   json.RawMessage `json:"route_id"`
	AccountID json.RawMessage `json:"account_id"`
	ModelID   json.RawMessage `json:"model_id"`
}

type chatDefaultJSON struct {
	Role      string `json:"role"`
	RouteID   string `json:"route_id,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	ModelID   string `json:"model_id,omitempty"`
}

func (h chatDefaults) put(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	person, ok := identity.SessionFrom(r.Context())
	if !ok {
		httpserver.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<12)
	choice, ok := readChatDefault(r)
	if !ok {
		httpserver.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": msgDefaultShape})
		return
	}
	user := person.UserID.String()
	if msg, err := h.usable(r.Context(), user, choice); err != nil {
		h.fail(w, h.msgSaveErr(), err)
		return
	} else if msg != "" {
		httpserver.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	if err := h.store.SetChatDefault(r.Context(), chat.Access{UserID: user}, h.role, choice); err != nil {
		h.fail(w, h.msgSaveErr(), err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, chatDefaultJSON{Role: h.role, RouteID: choice.RouteID, AccountID: choice.AccountID, ModelID: choice.ModelID})
}

func (h chatDefaults) clear(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	person, ok := identity.SessionFrom(r.Context())
	if !ok {
		httpserver.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var one [1]byte
	if r.URL.RawQuery != "" {
		httpserver.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": h.msgClear()})
		return
	}
	// Anything but a clean end of an empty body, a read error too, clears nothing.
	if n, err := io.ReadFull(r.Body, one[:]); n > 0 || !errors.Is(err, io.EOF) {
		httpserver.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": h.msgClear()})
		return
	}
	if err := h.store.ClearChatDefault(r.Context(), chat.Access{UserID: person.UserID.String()}, h.role); err != nil {
		h.fail(w, h.msgClrErr(), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h chatDefaults) fail(w http.ResponseWriter, msg string, err error) {
	if h.log != nil {
		h.log.Error(msg, "err", err)
	}
	httpserver.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": msg})
}

// readChatDefault decodes one whole choice: a route id alone, or an account
// id and a model id. Nulls, empty values, unknown fields, trailing JSON, a
// body over the limit the caller set and a query string are all refused.
func readChatDefault(r *http.Request) (chat.PersonalDefault, bool) {
	if r.URL.RawQuery != "" {
		return chat.PersonalDefault{}, false
	}
	var body chatDefaultBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil {
		return chat.PersonalDefault{}, false
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		return chat.PersonalDefault{}, false
	}
	switch {
	case body.RouteID != nil && body.AccountID == nil && body.ModelID == nil:
		id, ok := jsonString(body.RouteID)
		if !ok {
			return chat.PersonalDefault{}, false
		}
		id, ok = dashedUUID(id)
		return chat.PersonalDefault{RouteID: id}, ok
	case body.RouteID == nil && body.AccountID != nil && body.ModelID != nil:
		account, ok := jsonString(body.AccountID)
		if !ok {
			return chat.PersonalDefault{}, false
		}
		model, ok := jsonString(body.ModelID)
		if !ok {
			return chat.PersonalDefault{}, false
		}
		if account, ok = dashedUUID(account); !ok {
			return chat.PersonalDefault{}, false
		}
		account, model, err := chat.CheckPin(account, model)
		if err != nil || account == "" {
			return chat.PersonalDefault{}, false
		}
		return chat.PersonalDefault{AccountID: account, ModelID: model}, true
	default:
		return chat.PersonalDefault{}, false
	}
}

// jsonString reads a JSON string; null, another type and an empty or blank
// string are refused.
func jsonString(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	s = strings.TrimSpace(s)
	return s, s != ""
}

// dashedUUID accepts only the standard 36-character form and returns it in
// lowercase.
func dashedUUID(id string) (string, bool) {
	parsed, err := uuid.Parse(id)
	if err != nil || len(id) != 36 {
		return "", false
	}
	return parsed.String(), true
}

// usable says why the person cannot use the choice now, or "" when they can.
// An unknown id and one they may not use get the same answer.
func (h chatDefaults) usable(ctx context.Context, user string, choice chat.PersonalDefault) (string, error) {
	accounts, err := h.providers.List(ctx, user)
	if err != nil {
		return "", err
	}
	if choice.RouteID == "" {
		for _, a := range accounts {
			if a.ID == choice.AccountID && a.Share.CanUse && gateway.UsableModel(a, choice.ModelID) {
				return "", nil
			}
		}
		return msgDefaultModel, nil
	}
	routes, err := h.routes.List(ctx, user)
	if err != nil {
		return "", err
	}
	gateway.MarkUsable(routes, accounts)
	for _, route := range routes {
		if route.ID == choice.RouteID && route.CanUse && route.Capability == "chat" && route.Usable {
			return "", nil
		}
	}
	return msgDefaultRoute, nil
}
