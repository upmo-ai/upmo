package domain

// AgentModel is the route and model an agent sets for its runs. Each is empty
// when the agent has none.
type AgentModel struct {
	Route, Provider, Model string
}

// SavedChoice is the task owner's saved chat default: a route id, or an
// account and a model.
type SavedChoice struct {
	RouteID, AccountID, ModelID string
}

// ModelChoice is what a task turn asks the gateway for. Default says Route is
// the install's default, so the gateway may serve it from the owner's
// accounts. Stored says RouteID or the account pin is the owner's saved
// default. The pin is an account and a model, or a provider and a model,
// never both.
type ModelChoice struct {
	Route                                      string
	Default, Stored                            bool
	RouteID, PinAccount, PinProvider, PinModel string
}

// SavedEligible says the owner's saved default may apply: the agent sets none
// of its route and model fields.
func SavedEligible(agent AgentModel) bool {
	return agent.Route == "" && agent.Provider == "" && agent.Model == ""
}

// ChooseModel uses one level whole: the agent when it sets a route or a full
// model, else the owner's saved default when the agent sets nothing, else the
// install route. A level with no route uses install with Default set.
func ChooseModel(agent AgentModel, saved *SavedChoice, install string) ModelChoice {
	out := ModelChoice{Route: install, Default: true}
	full := agent.Provider != "" && agent.Model != ""
	switch {
	case agent.Route != "" || full:
		if agent.Route != "" {
			out.Route, out.Default = agent.Route, false
		}
		if full {
			out.PinProvider, out.PinModel = agent.Provider, agent.Model
		}
	case saved != nil && SavedEligible(agent):
		out.Stored = true
		if saved.RouteID != "" {
			out.RouteID = saved.RouteID
		} else {
			out.PinAccount, out.PinModel = saved.AccountID, saved.ModelID
		}
	}
	return out
}
