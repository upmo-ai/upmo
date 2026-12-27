package audit

import (
	"context"
	"net/netip"

	"github.com/google/uuid"
)

// Forwarded is what a request's scope hands the service that records its
// events for it: the request id and the client details the middleware read.
type Forwarded struct {
	RequestID string `json:"request_id,omitempty"`
	SourceIP  string `json:"source_ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
}

// Result is what a scope collected while another service's request ran: the
// reason and target Annotate set, and whether Record stored an event.
type Result struct {
	Reason     string `json:"reason,omitempty"`
	TargetType string `json:"target_type,omitempty"`
	TargetID   string `json:"target_id,omitempty"`
	Recorded   bool   `json:"recorded,omitempty"`
}

// Forward reads the request details of ctx's scope, empty outside a request.
func Forward(ctx context.Context) Forwarded {
	s, ok := ctx.Value(scopeKey{}).(*scope)
	if !ok {
		return Forwarded{}
	}
	return Forwarded{RequestID: s.requestID, SourceIP: s.sourceIP, UserAgent: s.userAgent}
}

// WithScope starts the scope of a request another service forwarded, as
// service and with an anonymous actor until WithActor names one. A request
// id that is not a uuid and an address that does not parse are dropped, so
// a bad field cannot fail the write it describes.
func WithScope(ctx context.Context, service string, f Forwarded) context.Context {
	s := &scope{service: service, actor: Actor{Type: "anonymous", CredentialType: "none"}, userAgent: f.UserAgent}
	if _, err := uuid.Parse(f.RequestID); err == nil {
		s.requestID = f.RequestID
	}
	if _, err := netip.ParseAddr(f.SourceIP); err == nil {
		s.sourceIP = f.SourceIP
	}
	return context.WithValue(ctx, scopeKey{}, s)
}

// ResultOf is what ctx's scope collected, empty outside a scope.
func ResultOf(ctx context.Context) Result {
	s, ok := ctx.Value(scopeKey{}).(*scope)
	if !ok {
		return Result{}
	}
	return Result{Reason: s.annotated.Reason, TargetType: s.annotated.TargetType, TargetID: s.annotated.TargetID, Recorded: s.recorded}
}

// Adopt merges the result of a request another service ran for ctx's: its
// annotation names a refusal, and an event it recorded counts as recorded,
// so the middleware writes no unrecorded fallback.
func Adopt(ctx context.Context, r Result) {
	Annotate(ctx, Event{Reason: r.Reason, TargetType: r.TargetType, TargetID: r.TargetID})
	if s, ok := ctx.Value(scopeKey{}).(*scope); ok && r.Recorded {
		s.recorded = true
	}
}
