package app

import (
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
)

// TurnRoute is where every round of one reply goes: the route, the chat it
// is billed to, and the pin, as settled by the reply worker's request.
// DefaultRoute says the route is the install's default. RouteID and Stored
// carry the person's saved default: Stored says the route id or the pin came
// from it, so the gateway may skip it when it went stale. NoFallback, with
// Stored, says a stale or used-up saved choice ends the call instead.
type TurnRoute struct {
	Route            string
	DefaultRoute     bool
	RouteID          string
	Stored           bool
	NoFallback       bool
	ChatID           string
	CredentialRef    string
	PinAccount       string
	PinProvider      string
	PinModel         string
	MaxOutputTokens  int
	DisableCoreTools bool
}

// Turns opens the model of a multi-round reply.
type Turns interface {
	Bind(route TurnRoute, onDelta func(string), onAttempt func(ModelAttempt)) agentloop.ModelClient
}
