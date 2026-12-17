package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// approvalJSON is an approval as the person who decides it sees it.
// Preview is the full question of a question approval.
type approvalJSON struct {
	ID              string `json:"id"`
	TaskID          string `json:"task_id"`
	Title           string `json:"title"`
	Action          string `json:"action"`
	Reason          string `json:"reason"`
	State           string `json:"state"`
	Preview         string `json:"preview"`
	UntrustedOrigin bool   `json:"untrusted_origin"`
}

// maxApprovalBody is the largest approve body: one answer of 4000 runes fits.
const maxApprovalBody = 16 << 10

func approvalBody(approval app.Approval) approvalJSON {
	return approvalJSON{
		ID:              approval.ID,
		TaskID:          approval.TaskID,
		Title:           approval.Title,
		Action:          approval.Action,
		Reason:          approval.Reason,
		State:           string(approval.State),
		Preview:         approval.Preview,
		UntrustedOrigin: approval.UntrustedOrigin,
	}
}

func (h Handler) approvals(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.Approvals == nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	listed, err := app.ListApprovals(r.Context(), h.Approvals, access)
	if refuse(w, err) {
		return
	}
	body := make([]approvalJSON, 0, len(listed))
	for _, approval := range listed {
		body = append(body, approvalBody(approval))
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) approve(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, domain.Approve)
}

func (h Handler) deny(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, domain.Deny)
}

func (h Handler) decide(w http.ResponseWriter, r *http.Request, kind domain.Kind) {
	access, ok := h.person(w, r)
	if !ok || (kind == domain.Approve && !h.stepUp(w, r)) {
		return
	}
	if h.Approvals == nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	var answer string
	if kind == domain.Approve {
		var input struct {
			Answer string `json:"answer"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxApprovalBody)).Decode(&input)
		var tooBig *http.MaxBytesError
		switch {
		case err == nil, errors.Is(err, io.EOF):
		case errors.As(err, &tooBig):
			writeError(w, http.StatusRequestEntityTooLarge, "That request is too large.")
			return
		default:
			writeError(w, http.StatusBadRequest, "the approval input was refused")
			return
		}
		answer = input.Answer
	}
	approval, err := app.DecideApproval(r.Context(), h.Approvals, access, r.PathValue("id"), kind, answer)
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, approvalBody(approval))
}
