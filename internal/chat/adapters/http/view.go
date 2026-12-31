package httpapi

import (
	"strings"
	"time"

	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
)

// summaryJSON is one chat in a list, and the answer to opening one.
type summaryJSON struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Preview      string `json:"preview"`
	LastActivity string `json:"last_activity"`
}

// chatJSON is one chat in full.
type chatJSON struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Lines       []lineJSON `json:"lines"`
	Tainted     bool       `json:"tainted"`
	PrivateRead bool       `json:"private_read"`
	CanEdit     bool       `json:"can_edit"`
	CanDelete   bool       `json:"can_delete"`
	Hold        *holdJSON  `json:"hold"`
}

type holdCallJSON struct {
	CallID          string `json:"call_id"`
	ToolName        string `json:"tool_name"`
	Op              string `json:"op"`
	Action          string `json:"action"`
	Preview         string `json:"preview"`
	UntrustedOrigin bool   `json:"untrusted_origin"`
}
type holdJSON struct {
	ID              string         `json:"id"`
	LineID          string         `json:"line_id"`
	Reason          string         `json:"reason"`
	Action          string         `json:"action"`
	Preview         string         `json:"preview"`
	UntrustedOrigin bool           `json:"untrusted_origin"`
	CanAllowForChat bool           `json:"can_allow_for_chat"`
	Calls           []holdCallJSON `json:"calls"`
}

// lineJSON is one line of a chat in full.
type lineJSON struct {
	ID           string   `json:"id"`
	Role         string   `json:"role"`
	Body         string   `json:"body"`
	AuthorID     *string  `json:"author_id"`
	AuthorName   *string  `json:"author_name"`
	AuthorAvatar *string  `json:"author_avatar"`
	Model        *string  `json:"model"`
	Tokens       int      `json:"tokens"`
	InputTokens  *int     `json:"input_tokens,omitempty"`
	OutputTokens *int     `json:"output_tokens,omitempty"`
	CacheRead    *int     `json:"cache_read,omitempty"`
	CacheWrite   *int     `json:"cache_write,omitempty"`
	Reasoning    *int     `json:"reasoning,omitempty"`
	DurationMS   *int64   `json:"duration_ms,omitempty"`
	CostUSD      *float64 `json:"cost_usd"`
	// CostMicroUSD is the exact cost, null when unknown. PriceSource names
	// where a known cost came from; Estimated says the gateway estimated it.
	CostMicroUSD  *int64  `json:"cost_micro_usd"`
	PriceSource   *string `json:"price_source"`
	Estimated     bool    `json:"estimated"`
	ContextWindow *int    `json:"context_window,omitempty"`
	ContextTokens *int    `json:"context_tokens,omitempty"`
	At            string  `json:"at"`
	// Status is done, failed, or stopped. ReplyTo is the user line a reply answers.
	// Attempts, on a failed line, are the models tried and why each failed.
	Status      string           `json:"status"`
	ReplyTo     *string          `json:"reply_to"`
	Attempts    []attemptJSON    `json:"attempts"`
	Attachments []attachmentJSON `json:"attachments,omitempty"`
	// Citations are the knowledge chunks the line cites, [] when none.
	Citations []citationJSON `json:"citations"`
	Turns     []turnJSON     `json:"turns"`
	// Route, Pin and AgentID, on a user line, are the picks it was sent with;
	// each is null when the person made no pick.
	Route   *string  `json:"route"`
	Pin     *pinJSON `json:"pin"`
	AgentID *string  `json:"agent_id"`
	// Pending, on a user line, says no reply has been stored for it yet.
	Pending bool `json:"pending"`
}

// attachmentJSON is compact metadata of one uploaded file on a user line.
type attachmentJSON struct {
	ImageID   string `json:"image_id,omitempty"`
	Name      string `json:"name"`
	Mime      string `json:"mime"`
	SizeBytes int    `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
}

// citationJSON is one knowledge chunk a line cites as [id].
type citationJSON struct {
	ID       string `json:"id"`
	SourceID string `json:"source_id"`
	Revision int    `json:"revision"`
	Seq      int    `json:"seq"`
	Title    string `json:"title"`
}

// pinJSON is the model a user line was pinned to. The account is left out
// for anyone but the line's author.
type pinJSON struct {
	AccountID string `json:"account_id,omitempty"`
	Model     string `json:"model"`
}

// attemptJSON is one model a reply tried and the phrase for why it failed.
// Limit and ResetsOn are the spend limit facts, already masked for the reader.
type attemptJSON struct {
	Model    string `json:"model"`
	Reason   string `json:"reason"`
	Limit    string `json:"limit,omitempty"`
	ResetsOn string `json:"resets_on,omitempty"`
}

// allowanceJSON is one tool a person allowed for a chat, and when.
type allowanceJSON struct {
	Tool      string `json:"tool"`
	CreatedAt string `json:"created_at"`
}

func summaryBody(summary app.ChatSummary) summaryJSON {
	return summaryJSON{
		ID:           summary.ID,
		Title:        summary.Title,
		Preview:      summary.Preview,
		LastActivity: summary.LastActivity.UTC().Format(time.RFC3339Nano),
	}
}

func chatBody(chat app.Chat) chatJSON {
	body := chatJSON{ID: chat.ID, Title: chat.Title, Lines: make([]lineJSON, 0, len(chat.Lines)), Tainted: chat.Tainted, PrivateRead: chat.PrivateRead, CanEdit: chat.CanEdit, CanDelete: chat.CanDelete}
	if chat.Hold != nil {
		hold := chat.Hold
		body.Hold = &holdJSON{ID: hold.ID, LineID: hold.LineID, Reason: hold.Reason, Action: hold.Action, Preview: hold.Preview, UntrustedOrigin: hold.UntrustedOrigin, CanAllowForChat: hold.CanAllowForChat, Calls: make([]holdCallJSON, 0, len(hold.Calls))}
		for _, call := range hold.Calls {
			body.Hold.Calls = append(body.Hold.Calls, holdCallJSON{CallID: call.CallID, ToolName: call.ToolName, Op: call.Op, Action: call.Action, Preview: call.Preview, UntrustedOrigin: call.UntrustedOrigin})
		}
	}
	for _, line := range chat.Lines {
		body.Lines = append(body.Lines, lineBody(line))
	}
	return body
}

type turnJSON struct {
	Seq          int    `json:"seq"`
	Role         string `json:"role"`
	ToolName     string `json:"tool_name"`
	Action       string `json:"action"`
	Preview      string `json:"preview"`
	Output       string `json:"output"`
	OutputHidden bool   `json:"output_hidden"`
	Offloaded    bool   `json:"offloaded"`
	IsError      bool   `json:"is_error"`
	Reason       string `json:"reason"`
	Tainted      bool   `json:"tainted"`
}

func capped(text string, limit int) string {
	for i := range text {
		if limit == 0 {
			return text[:i] + "…"
		}
		limit--
	}
	return text
}

// An approval placeholder precedes its block. A real result follows it.
func heldPlaceholder(t app.Turn, later []app.Turn) bool {
	if t.IsError || t.ToolID == "" {
		return false
	}
	for _, next := range later {
		if next.Role == "assistant" {
			break
		}
		if next.Role == "blocked" && next.ToolID == t.ToolID {
			return true
		}
	}
	return false
}

func turnBodies(line app.Line) []turnJSON {
	rows := []turnJSON{}
	if line.Role != "assistant" {
		return rows
	}
	var calls app.RoundCalls
	for i, t := range line.Turns {
		switch t.Role {
		case "assistant":
			calls = t.Calls()
			continue
		case "tool":
			if heldPlaceholder(t, line.Turns[i+1:]) {
				continue
			}
		case "blocked", "simulated":
		default:
			continue
		}
		name := capped(t.ToolName, 120)
		if strings.TrimSpace(t.ToolName) == "" {
			name = "tool"
		}
		action, preview := calls.Preview(t)
		if action == "" {
			action = name
		}
		row := turnJSON{
			Seq: t.Seq, Role: t.Role, ToolName: name, Action: action, Preview: preview,
			OutputHidden: t.Redacted, Offloaded: t.Offloaded, IsError: t.IsError, Tainted: t.Tainted,
		}
		if !t.Redacted {
			switch {
			case t.Role == "blocked":
				row.Reason = t.Body
				if row.Reason == "ask" {
					row.Reason = "Needed approval"
				}
			case t.Offloaded:
				row.Output = "Output stored separately"
			default:
				row.Output = capped(t.Body, 4000)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// lineBody shapes one line for the wire. Cost is micro-dollars in the store
// and dollars here; unknown stays null rather than zero.
func lineBody(line app.Line) lineJSON {
	var cost *float64
	if line.CostMicroUSD != nil {
		usd := float64(*line.CostMicroUSD) / 1e6
		cost = &usd
	}
	attempts := make([]attemptJSON, 0, len(line.Attempts))
	for _, attempt := range line.Attempts {
		attempts = append(attempts, attemptJSON{Model: attempt.Model, Reason: domain.Reason(attempt.Class), Limit: attempt.Limit, ResetsOn: attempt.ResetsOn})
	}
	citations := make([]citationJSON, 0, len(line.Citations))
	for _, c := range line.Citations {
		citations = append(citations, citationJSON{ID: c.ID, SourceID: c.SourceID, Revision: c.Revision, Seq: c.Seq, Title: c.Title})
	}
	var pin *pinJSON
	if line.PinModel != nil {
		pin = &pinJSON{Model: *line.PinModel}
		if line.PinAccount != nil {
			pin.AccountID = *line.PinAccount
		}
	}
	var attachments []attachmentJSON
	if len(line.Attachments) > 0 {
		attachments = make([]attachmentJSON, 0, len(line.Attachments))
		for _, att := range line.Attachments {
			body := attachmentJSON{
				Name:      att.Name,
				Mime:      att.Mime,
				SizeBytes: att.SizeBytes,
				SHA256:    att.SHA256,
			}
			if att.IsImage() {
				body.ImageID = att.ID
			}
			attachments = append(attachments, body)
		}
	}
	return lineJSON{
		ID:            line.ID,
		Role:          line.Role,
		Body:          line.Body,
		AuthorID:      line.AuthorID,
		AuthorName:    line.AuthorName,
		AuthorAvatar:  line.AuthorAvatar,
		Model:         line.Model,
		Tokens:        line.Tokens,
		InputTokens:   line.InputTokens,
		OutputTokens:  line.OutputTokens,
		CacheRead:     line.CacheRead,
		CacheWrite:    line.CacheWrite,
		Reasoning:     line.Reasoning,
		DurationMS:    line.DurationMS,
		CostUSD:       cost,
		CostMicroUSD:  line.CostMicroUSD,
		PriceSource:   line.PriceSource,
		Estimated:     line.Estimated,
		ContextWindow: line.ContextWindow,
		ContextTokens: line.ContextTokens,
		At:            line.At.UTC().Format(time.RFC3339Nano),
		Status:        line.Status,
		ReplyTo:       line.ReplyTo,
		Attempts:      attempts,
		Attachments:   attachments,
		Citations:     citations,
		Turns:         turnBodies(line),
		Route:         line.Route,
		Pin:           pin,
		AgentID:       line.AgentID,
		Pending:       line.Pending,
	}
}
