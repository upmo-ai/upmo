package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// EmbedSizeHeader carries the refused vector size on a test RPC.
const EmbedSizeHeader = "Upmo-Embed-Size"

const embeddingSettingBody = 64 << 10

// EmbeddingSettingsHandler serves workspace embedding-model settings.
type EmbeddingSettingsHandler struct {
	Service app.EmbeddingSettings
	Access  func(*http.Request) (string, bool)
	StepUp  func(*http.Request) bool
	Log     *slog.Logger
}

// MountEmbeddingSettings registers the embedding setting routes. guard runs first.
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

func (h EmbeddingSettingsHandler) person(w http.ResponseWriter, r *http.Request) (string, bool) {
	user, ok := signedInPerson(w, r, h.Access)
	return user, ok
}

func (h EmbeddingSettingsHandler) get(w http.ResponseWriter, r *http.Request) {
	user, ok := h.person(w, r)
	if !ok {
		return
	}
	setting, err := h.Service.Get(r.Context(), user)
	if err != nil {
		h.refuse(w, err)
		return
	}
	writeRouteJSON(w, http.StatusOK, setting)
}

func (h EmbeddingSettingsHandler) estimate(w http.ResponseWriter, r *http.Request) {
	user, ok := h.person(w, r)
	if !ok {
		return
	}
	if err := h.Service.MayChange(r.Context(), user); err != nil {
		h.refuse(w, err)
		return
	}
	in, ok := decodeEmbeddingSetting(w, r)
	if !ok {
		return
	}
	out, err := h.Service.Estimate(r.Context(), user, in)
	if err != nil {
		h.refuse(w, err)
		return
	}
	writeRouteJSON(w, http.StatusOK, out)
}

func (h EmbeddingSettingsHandler) put(w http.ResponseWriter, r *http.Request) {
	user, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.StepUp == nil || !h.StepUp(r) {
		writeRouteError(w, http.StatusForbidden, "sign in again")
		return
	}
	if err := h.Service.MayChange(r.Context(), user); err != nil {
		h.refuse(w, err)
		return
	}
	in, ok := decodeEmbeddingSetting(w, r)
	if !ok {
		return
	}
	if err := h.Service.Start(r.Context(), user, in); err != nil {
		h.refuse(w, err)
		return
	}
	setting, err := h.Service.Get(r.Context(), user)
	if err != nil {
		h.refuse(w, err)
		return
	}
	writeRouteJSON(w, http.StatusAccepted, setting)
}

func decodeEmbeddingSetting(w http.ResponseWriter, r *http.Request) (app.EmbeddingInput, bool) {
	var body struct {
		AccountID string `json:"account_id"`
		Model     string `json:"model"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, embeddingSettingBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeRouteError(w, http.StatusBadRequest, "bad request")
		return app.EmbeddingInput{}, false
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		writeRouteError(w, http.StatusBadRequest, "bad request")
		return app.EmbeddingInput{}, false
	}
	return app.EmbeddingInput{AccountID: body.AccountID, Model: body.Model}, true
}

func (h EmbeddingSettingsHandler) refuse(w http.ResponseWriter, err error) {
	var invalid domain.Invalid
	var statusError interface{ StatusCode() int }
	var testErr app.EmbeddingTestError
	var sizeError interface{ EmbedSize() int }
	switch {
	case errors.As(err, &invalid):
		writeRouteError(w, http.StatusUnprocessableEntity, string(invalid))
	case errors.Is(err, app.ErrEmbeddingAccount):
		writeRouteError(w, http.StatusUnprocessableEntity, "Choose a house account, or one shared with everyone, that can embed text.")
	case errors.Is(err, app.ErrEmbeddingForbidden):
		writeRouteError(w, http.StatusForbidden, "forbidden")
	case errors.Is(err, app.ErrEmbeddingRunning):
		writeRouteError(w, http.StatusConflict, "A reindex is already running.")
	case errors.Is(err, app.ErrEmbeddingTest):
		writeRouteError(w, http.StatusServiceUnavailable, "The gateway is not set up.")
	case errors.As(err, &testErr) && errors.As(testErr.Err, &statusError) && statusError.StatusCode() == http.StatusTooManyRequests:
		writeRouteError(w, http.StatusTooManyRequests, "The workspace has reached its spending limit.")
	case errors.As(err, &testErr) && errors.As(testErr.Err, &statusError) && statusError.StatusCode() == http.StatusUnprocessableEntity:
		message := domain.ErrTestEmbedding.Error()
		if errors.As(testErr.Err, &sizeError) && sizeError.EmbedSize() > domain.EmbedDim {
			message = fmt.Sprintf("This model returns %d numbers per vector. Upmo needs %d or fewer.", sizeError.EmbedSize(), domain.EmbedDim)
		}
		writeRouteError(w, http.StatusUnprocessableEntity, message)
	case errors.As(err, &testErr):
		writeRouteError(w, http.StatusUnprocessableEntity, "The test call to this model failed.")
	default:
		if h.Log != nil {
			h.Log.Error("embedding settings failed", "err", err)
		}
		writeRouteError(w, http.StatusInternalServerError, "embedding settings")
	}
}
