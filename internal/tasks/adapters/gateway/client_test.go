package gateway

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
)

func TestClientUsesTaskSourceAndRejectsInvalidIdentity(t *testing.T) {
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":1,"output_tokens":2,"cost_micro_usd":17}}`)
	}))
	defer server.Close()
	client, err := Open(server.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{TaskID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01", RunID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03", UserID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04", TeamID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa05", Route: "work", PinProvider: "fake", PinModel: "model", Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}}}
	if _, err := client.Complete(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if received["source"] != "task" || received["source_id"] != request.TaskID || received["run_id"] != request.RunID || received["agent_id"] != request.AgentID || received["user_id"] != request.UserID || received["team_id"] != request.TeamID {
		t.Fatalf("task gateway identity = %#v", received)
	}
	if _, ok := received["chat_id"]; ok {
		t.Fatalf("task request unexpectedly contains chat_id: %#v", received)
	}
	if received["route"] != request.Route || received["pin"] == nil {
		t.Fatalf("route/pin missing: %#v", received)
	}
	request.AgentID = "not-a-uuid"
	if _, err := client.Complete(t.Context(), request); err == nil {
		t.Fatal("invalid task identity accepted")
	}
}

func TestClientWrapsTransportError(t *testing.T) {
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client, err := Open(server.URL, secret)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	server.Close()

	request := Request{
		TaskID:   "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01",
		RunID:    "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02",
		AgentID:  "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03",
		UserID:   "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04",
		Route:    "work",
		Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}},
	}
	_, err = client.Complete(t.Context(), request)
	if !errors.Is(err, ErrTransport) {
		t.Fatalf("closed server err = %v, want ErrTransport", err)
	}
}
