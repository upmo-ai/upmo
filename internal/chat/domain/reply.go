package domain

import (
	"errors"
	"regexp"
	"strings"
)

// ReplyRunes is the longest reply a model may add to a chat.
const ReplyRunes = 64000

// Line statuses. A reply is done, or failed when it broke off.
const (
	StatusDone    = "done"
	StatusFailed  = "failed"
	StatusStopped = "stopped"
)

// Roles of a line.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// ErrRoute is a route name that cannot be one.
var ErrRoute = errors.New("chat: route")

var routeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Route trims the route a person picked for a line. Empty is allowed and
// means the default route.
func Route(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name != "" && !routeName.MatchString(name) {
		return "", ErrRoute
	}
	return name, nil
}

// Attempt is one model a reply tried and the class of the failure that ended
// it. It is stored on a failed line and sent as a notice before a fallback.
type Attempt struct {
	Model string `json:"model"`
	Class string `json:"class"`
	// Limit and ResetsOn name the spend limit that refused the attempt and the
	// day it resets. Only the person who asked may read them.
	Limit    string `json:"limit,omitempty"`
	ResetsOn string `json:"resets_on,omitempty"`
}

// Reason is the phrase a person sees for a failure class. It never carries a
// provider's own words.
func Reason(class string) string {
	switch class {
	case "rate_limit":
		return "rate limited"
	case "limit_reached":
		return "spend limit reached"
	case "transient":
		return "not reachable"
	case "credential":
		return "key rejected"
	case "model_access", "overloaded":
		return "model unavailable"
	case "no_model":
		return "no usable model yet: add a provider and enable a model"
	case "no_route":
		return "the chosen route does not exist"
	case "timeout":
		return "timed out"
	case "rounds":
		return "the reply took too many steps"
	case "hold":
		return "the reply needed an approval, which chat cannot ask for yet"
	case "empty":
		return "the model gave no answer"
	case "context_exceeded":
		return "this chat is too long for this model"
	case "unsupported_input":
		return "cannot read images"
	case "access":
		return "you no longer have access to this chat"
	case "unwritten":
		return "the reply could not be written"
	case "no_replies":
		return "replies are not set up"
	case ClassAgent:
		return "that agent is not available"
	default:
		return "stopped"
	}
}
