package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/platform/audit"
)

const embeddingSettingBody = 64 << 10

// EmbeddingSettingsHandler serves the setting that selects the next embedding
// reindex. Test performs the signed gateway test call after local validation.
type EmbeddingSettingsHandler struct {
	Pool   *pgxpool.Pool
	Access func(*http.Request) (string, bool)
	Allow  func(context.Context, string) (string, error)
	StepUp func(*http.Request) bool
	Test   func(context.Context, string, string, string) error
}

func (h EmbeddingSettingsHandler) MountEmbeddingSettings(mux *http.ServeMux, guard func(http.Handler) http.Handler) {
	wrap := func(next http.HandlerFunc) http.Handler {
		if guard == nil {
			return next
		}
		return guard(next)
	}
	mux.Handle("GET /api/settings/embedding", wrap(h.get))
	mux.Handle("POST /api/settings/embedding/estimate", wrap(h.estimate))
	mux.Handle("PUT /api/settings/embedding", wrap(h.put))
}

type embeddingAccountJSON struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	House bool   `json:"house"`
}

type embeddingSettingJSON struct {
	Account   *embeddingAccountJSON `json:"account"`
	Model     string                `json:"model"`
	CanChange bool                  `json:"can_change"`
	Reindex   any                   `json:"reindex"`
}

type embeddingInput struct {
	AccountID string `json:"account_id"`
	Model     string `json:"model"`
}

func (h EmbeddingSettingsHandler) person(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	if h.Access == nil {
		embeddingError(w, http.StatusUnauthorized, "unauthorized")
		return "", "", false
	}
	user, ok := h.Access(r)
	if !ok || user == "" {
		embeddingError(w, http.StatusUnauthorized, "unauthorized")
		return "", "", false
	}
	allow := ""
	if h.Allow != nil {
		var err error
		allow, err = h.Allow(r.Context(), user)
		if err != nil {
			embeddingError(w, http.StatusInternalServerError, "embedding settings")
			return "", "", false
		}
	}
	return user, allow, true
}

func (h EmbeddingSettingsHandler) get(w http.ResponseWriter, r *http.Request) {
	h.write(w, r, http.StatusOK)
}

func (h EmbeddingSettingsHandler) write(w http.ResponseWriter, r *http.Request, status int) {
	user, allow, ok := h.person(w, r)
	if !ok {
		return
	}
	tx, err := h.begin(r.Context(), user, allow)
	if err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var accountID, model string
	if err := tx.QueryRow(r.Context(), `SELECT COALESCE(account_id::text, ''), model FROM identity.embedding_model()`).Scan(&accountID, &model); err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	out := embeddingSettingJSON{Model: model, CanChange: allow != ""}
	if accountID != "" {
		var account embeddingAccountJSON
		if err := tx.QueryRow(r.Context(), `SELECT id::text, name, house FROM gateway.provider_accounts WHERE id=$1::uuid`, accountID).Scan(&account.ID, &account.Label, &account.House); err == nil {
			out.Account = &account
		} else if !errors.Is(err, pgx.ErrNoRows) {
			embeddingError(w, http.StatusInternalServerError, "embedding settings")
			return
		}
	}
	if allow != "" {
		var row struct {
			State, AccountID, Model, Error string
			Total, Done                    int64
			StartedAt                      time.Time
			FinishedAt                     *time.Time
		}
		err := tx.QueryRow(r.Context(), `SELECT state, account_id::text, model, total, done, error, started_at, finished_at FROM gateway.embedding_reindex WHERE id`).Scan(&row.State, &row.AccountID, &row.Model, &row.Total, &row.Done, &row.Error, &row.StartedAt, &row.FinishedAt)
		if err == nil {
			out.Reindex = map[string]any{"state": row.State, "account_id": row.AccountID, "model": row.Model, "total": row.Total, "done": row.Done, "error": row.Error, "started_at": row.StartedAt, "finished_at": row.FinishedAt}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			embeddingError(w, http.StatusInternalServerError, "embedding settings")
			return
		}
	}
	embeddingJSON(w, status, out)
}

func (h EmbeddingSettingsHandler) estimate(w http.ResponseWriter, r *http.Request) {
	user, allow, ok := h.person(w, r)
	if !ok {
		return
	}
	if allow == "" {
		embeddingError(w, http.StatusForbidden, "forbidden")
		return
	}
	in, ok := decodeEmbedding(w, r)
	if !ok {
		return
	}
	tx, err := h.begin(r.Context(), user, allow)
	if err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	account, err := candidate(r.Context(), tx, in)
	if err != nil {
		embeddingError(w, http.StatusUnprocessableEntity, "Choose a house account, or one shared with everyone, that can embed text.")
		return
	}
	var chunks, facts, bytes int64
	if err := tx.QueryRow(r.Context(), `SELECT chunks, facts, bytes FROM gateway.embedding_reindex_size()`).Scan(&chunks, &facts, &bytes); err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	embeddingJSON(w, http.StatusOK, map[string]any{"chunks": chunks, "facts": facts, "tokens": (bytes + 3) / 4, "cost_micro_usd": nil, "cost_source": "unknown", "account": account})
}

func (h EmbeddingSettingsHandler) put(w http.ResponseWriter, r *http.Request) {
	user, allow, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.StepUp == nil || !h.StepUp(r) {
		embeddingError(w, http.StatusForbidden, "sign in again")
		return
	}
	if allow == "" {
		embeddingError(w, http.StatusForbidden, "forbidden")
		return
	}
	in, ok := decodeEmbedding(w, r)
	if !ok {
		return
	}
	tx, err := h.begin(r.Context(), user, allow)
	if err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	var running bool
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM gateway.embedding_reindex WHERE id AND state = 'running')`).Scan(&running); err != nil {
		_ = tx.Rollback(r.Context())
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	if running {
		_ = tx.Rollback(r.Context())
		embeddingError(w, http.StatusConflict, "A reindex is already running.")
		return
	}
	if _, err := candidate(r.Context(), tx, in); err != nil {
		_ = tx.Rollback(r.Context())
		embeddingError(w, http.StatusUnprocessableEntity, "Choose a house account, or one shared with everyone, that can embed text.")
		return
	}
	if err := tx.Rollback(r.Context()); err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	if h.Test == nil {
		embeddingError(w, http.StatusServiceUnavailable, "The gateway is not set up.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if err := h.Test(ctx, user, in.AccountID, in.Model); err != nil {
		var statusError interface{ StatusCode() int }
		if errors.As(err, &statusError) && statusError.StatusCode() == http.StatusTooManyRequests {
			embeddingError(w, http.StatusTooManyRequests, "The workspace has reached its spending limit.")
			return
		}
		if errors.As(err, &statusError) && statusError.StatusCode() == http.StatusUnprocessableEntity {
			embeddingError(w, http.StatusUnprocessableEntity, "This model does not return vectors of 1024 numbers.")
			return
		}
		embeddingError(w, http.StatusUnprocessableEntity, "The test call to this model failed.")
		return
	}
	tx, err = h.begin(r.Context(), user, allow)
	if err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var previousAccount, previousModel string
	if err := tx.QueryRow(r.Context(), `SELECT COALESCE(account_id::text, ''), model FROM identity.embedding_model()`).Scan(&previousAccount, &previousModel); err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	if _, err := tx.Exec(r.Context(), `SELECT gateway.start_embedding_reindex($1::uuid, $2)`, in.AccountID, in.Model); err != nil {
		embeddingError(w, http.StatusConflict, "A reindex is already running.")
		return
	}
	if err := audit.Record(r.Context(), tx, audit.Event{Action: audit.EmbeddingUpdate, Outcome: audit.Success, TargetID: "workspace", Changes: audit.Changes{Values: map[string]audit.Change{"account_id": {From: previousAccount, To: in.AccountID}, "model": {From: previousModel, To: in.Model}}}}); err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		embeddingError(w, http.StatusInternalServerError, "embedding settings")
		return
	}
	h.write(w, r, http.StatusAccepted)
}

func (h EmbeddingSettingsHandler) begin(ctx context.Context, user, allow string) (pgx.Tx, error) {
	if h.Pool == nil {
		return nil, errors.New("gateway: no database")
	}
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true), set_config('upmo.teams', '', true)`, user, allow); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func candidate(ctx context.Context, tx pgx.Tx, in embeddingInput) (embeddingAccountJSON, error) {
	var account embeddingAccountJSON
	var adapter, baseURL string
	err := tx.QueryRow(ctx, `SELECT id::text, name, house, adapter, base_url FROM gateway.provider_accounts AS a WHERE a.id=$1::uuid AND a.enabled AND (a.house OR a.visibility='everyone') AND NOT EXISTS (SELECT 1 FROM gateway.provider_models AS pm WHERE pm.account_id=a.id AND pm.model=$2 AND pm.retired)`, in.AccountID, in.Model).Scan(&account.ID, &account.Label, &account.House, &adapter, &baseURL)
	if err != nil || !EmbedAdapter(adapter, baseURL) {
		return embeddingAccountJSON{}, errors.New("gateway: embedding account refused")
	}
	return account, nil
}

func decodeEmbedding(w http.ResponseWriter, r *http.Request) (embeddingInput, bool) {
	var in embeddingInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, embeddingSettingBody))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		embeddingError(w, http.StatusBadRequest, "bad request")
		return embeddingInput{}, false
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		embeddingError(w, http.StatusBadRequest, "bad request")
		return embeddingInput{}, false
	}
	if _, err := uuid.Parse(in.AccountID); err != nil || len(strings.TrimSpace(in.Model)) == 0 || len(strings.TrimSpace(in.Model)) > 120 {
		embeddingError(w, http.StatusUnprocessableEntity, "invalid embedding setting")
		return embeddingInput{}, false
	}
	in.Model = strings.TrimSpace(in.Model)
	return in, true
}

func embeddingJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func embeddingError(w http.ResponseWriter, status int, text string) {
	embeddingJSON(w, status, map[string]string{"error": text})
}
