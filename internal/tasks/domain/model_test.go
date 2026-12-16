package domain

import "testing"

func TestChooseModel(t *testing.T) {
	const install = "house"
	savedRoute := &SavedChoice{RouteID: "018f3b2c-7a10-7c4a-8e11-0000000000r1"}
	savedModel := &SavedChoice{AccountID: "018f3b2c-7a10-7c4a-8e11-0000000000a1", ModelID: "saved-model"}
	nothing := ModelChoice{Route: install, Default: true}
	for _, tc := range []struct {
		name  string
		agent AgentModel
		saved *SavedChoice
		want  ModelChoice
	}{
		{"agent route", AgentModel{Route: "work"}, nil, ModelChoice{Route: "work"}},
		{"agent route and model", AgentModel{Route: "work", Provider: "openai", Model: "gpt"}, savedRoute, ModelChoice{Route: "work", PinProvider: "openai", PinModel: "gpt"}},
		{"agent model only", AgentModel{Provider: "openai", Model: "gpt"}, savedModel, ModelChoice{Route: install, Default: true, PinProvider: "openai", PinModel: "gpt"}},
		{"agent provider only ignores a saved route", AgentModel{Provider: "openai"}, savedRoute, nothing},
		{"agent model id only ignores a saved model", AgentModel{Model: "gpt"}, savedModel, nothing},
		{"saved route", AgentModel{}, savedRoute, ModelChoice{Route: install, Default: true, Stored: true, RouteID: savedRoute.RouteID}},
		{"saved model", AgentModel{}, savedModel, ModelChoice{Route: install, Default: true, Stored: true, PinAccount: savedModel.AccountID, PinModel: "saved-model"}},
		{"nothing saved", AgentModel{}, nil, nothing},
		{"agent route ignores a saved route", AgentModel{Route: "work"}, savedRoute, ModelChoice{Route: "work"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChooseModel(tc.agent, tc.saved, install); got != tc.want {
				t.Fatalf("ChooseModel = %+v, want %+v", got, tc.want)
			}
		})
	}
}
