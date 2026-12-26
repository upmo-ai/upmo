package httpapi

import (
	"bytes"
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
	ID              string             `json:"id"`
	TaskID          string             `json:"task_id"`
	Title           string             `json:"title"`
	Action          string             `json:"action"`
	Reason          string             `json:"reason"`
	State           string             `json:"state"`
	Preview         string             `json:"preview"`
	UntrustedOrigin bool               `json:"untrusted_origin"`
	Calls           []approvalCallJSON `json:"calls"`
}

// approvalCallJSON is one held call, with no raw arguments, digest, target or sinks.
type approvalCallJSON struct {
	CallID          string `json:"call_id"`
	ToolName        string `json:"tool_name"`
	Op              string `json:"op"`
	Action          string `json:"action"`
	Preview         string `json:"preview"`
	UntrustedOrigin bool   `json:"untrusted_origin"`
}

// maxApprovalBody is the largest approve or deny body: one answer or note of 4000 runes fits.
const maxApprovalBody = 16 << 10

func approvalBody(approval app.Approval) approvalJSON {
	calls := make([]approvalCallJSON, 0, len(approval.Calls))
	for _, call := range approval.Calls {
		calls = append(calls, approvalCallJSON(call))
	}
	return approvalJSON{
		ID:              approval.ID,
		TaskID:          approval.TaskID,
		Title:           approval.Title,
		Action:          approval.Action,
		Reason:          approval.Reason,
		State:           string(approval.State),
		Preview:         approval.Preview,
		UntrustedOrigin: approval.UntrustedOrigin,
		Calls:           calls,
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
	// Approve takes a question's answer or a check hold's note, deny a plan's note. Deny refuses an
	// unknown field so a misspelled note is not dropped without a word.
	var approveInput struct {
		Answer string `json:"answer"`
	}
	var denyInput struct {
		Note string `json:"note"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxApprovalBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "That request is too large.")
		return
	}
	if err == nil {
		// The body is empty or exactly one JSON value: a second value or trailing data is refused.
		dec := json.NewDecoder(bytes.NewReader(raw))
		var input any = &approveInput
		if kind == domain.Deny {
			dec.DisallowUnknownFields()
			input = &denyInput
		}
		switch err = dec.Decode(input); {
		case errors.Is(err, io.EOF):
			err = nil
		case err == nil && !errors.Is(dec.Decode(&json.RawMessage{}), io.EOF):
			err = errors.New("trailing data")
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "the approval input was refused")
		return
	}
	body := approveInput.Answer
	if kind == domain.Deny {
		body = denyInput.Note
	}
	approval, err := app.DecideApproval(r.Context(), h.Approvals, access, r.PathValue("id"), kind, body)
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, approvalBody(approval))
}
