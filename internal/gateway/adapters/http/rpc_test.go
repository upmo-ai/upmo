package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

type missingChatRoute struct{ err error }

func (r missingChatRoute) ByName(context.Context, string) (domain.Route, error) {
	return domain.Route{}, r.err
}

type noChatAccounts struct{}

func (noChatAccounts) ChatAccounts(context.Context, string, []string) ([]domain.Provider, error) {
	return nil, nil
}

type countingStream struct{ calls int }

func (c *countingStream) ChatStream(_ context.Context, _ app.Attempt, _ domain.Request, emit func(string) error) (domain.Usage, domain.FailureClass, error) {
	c.calls++
	return domain.Usage{}, domain.ClassOK, emit("unexpected")
}

type countingLedger struct{ rows int }

func (l *countingLedger) Record(context.Context, domain.Entry) error {
	l.rows++
	return nil
}

type fixedChatRoute struct{ route domain.Route }

func (r fixedChatRoute) ByName(context.Context, string) (domain.Route, error) { return r.route, nil }

type fixedChatSecrets struct{}

func (fixedChatSecrets) Read(context.Context, app.KeyRequest) (app.Key, error) {
	return app.Key{Secret: "secret"}, nil
}

// visionPrices says every model accepts images, so only the part itself can be refused.
type visionPrices struct{}

func (visionPrices) Price(context.Context, string, string) (domain.Price, bool, error) {
	return domain.Price{}, false, nil
}

func (visionPrices) ModelInputs(context.Context, string, string, string) ([]string, bool, error) {
	return []string{domain.InputText, domain.InputImage}, true, nil
}

func (visionPrices) SuggestModelForInput(context.Context, string, string, string) (string, bool, error) {
	return "", false, nil
}

type noVisionPrices struct{ visionPrices }

func (noVisionPrices) ModelInputs(context.Context, string, string, string) ([]string, bool, error) {
	return []string{domain.InputText}, true, nil
}

func postChatStream(d app.Dispatch, fields string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	Handler{Dispatch: d}.Mount(mux)
	body := fmt.Sprintf(`{"route":"ghost","prompt":"hi","user_id":"018f3b2c-7a10-7c4a-8e11-0000000000a1",%s}`, fields)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, PathChatStream, strings.NewReader(body)))
	return rec
}

func TestChatStreamWithAKeyKeepsThePlainRefusal(t *testing.T) {
	d := app.Dispatch{Routes: missingChatRoute{domain.ErrNoRoute}, Accounts: noChatAccounts{}}
	rec := postChatStream(d, `"source":"chat","default_route":true,"credential_ref":"byok"`)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != "gateway: no route\n" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

// UPM-565: a reindex request keeps the system-only shape check and still
// validates the remaining actor fields.
func TestReindexEmbedBodyChecksActor(t *testing.T) {
	err := (embedBody{Reindex: true, actorBody: actorBody{
		Source: domain.SourceSystem, SourceID: "not-a-uuid",
	}}).check()
	if err == nil || err.Error() != "Use valid IDs for the payer and source." {
		t.Fatalf("reindex body = %v", err)
	}
}

func TestTestEmbedBodyRefusesCallerControlledFields(t *testing.T) {
	valid := embedBody{Test: &struct {
		AccountID string `json:"account_id"`
		Model     string `json:"model"`
	}{AccountID: "018f3b2c-7a10-7c4a-8e11-0000000000a1", Model: "embed"}, actorBody: actorBody{UserID: "018f3b2c-7a10-7c4a-8e11-0000000000a2", Source: domain.SourceSystem}}
	if err := valid.check(); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []embedBody{
		{Test: valid.Test, Route: "route", actorBody: valid.actorBody},
		{Test: valid.Test, CredentialRef: "key", actorBody: valid.actorBody},
		{Test: valid.Test, Inputs: []string{"text"}, actorBody: valid.actorBody},
		{Test: valid.Test, Reindex: true, actorBody: valid.actorBody},
		{Test: valid.Test, actorBody: actorBody{Source: domain.SourceKnowledge}},
	} {
		if err := changed.check(); !errors.Is(err, domain.ErrTestEmbedBody) {
			t.Fatalf("test body error = %v, want fixed refusal", err)
		}
	}
}

func TestChatStreamRefusesABadImagePart(t *testing.T) {
	provider := &countingStream{}
	ledger := &countingLedger{}
	account := domain.Account{ID: "a", Adapter: "recording", CredentialRef: "house", House: true}
	d := app.Dispatch{
		Routes:  fixedChatRoute{route: domain.Route{Name: "draft", Capability: domain.CapChat, Links: []domain.Link{{Position: 1, Account: account, Model: "m"}}}},
		Secrets: fixedChatSecrets{},
		Prices:  visionPrices{},
		Ledger:  ledger,
		Stream:  map[string]app.StreamChatter{"recording": provider},
	}
	mux := http.NewServeMux()
	Handler{Dispatch: d}.Mount(mux)
	body := `{"route":"draft","source":"system","messages":[{"role":"user","parts":[{"kind":"image","mime_type":"image/png","data":"bad base64","name":"private.png","url":"https://bad.example/image"}]}]}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, PathChatStream, strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || provider.calls != 0 || ledger.rows != 0 || strings.Contains(rec.Body.String(), "bad base64") || strings.Contains(rec.Body.String(), "private.png") || strings.Contains(rec.Body.String(), "bad.example") {
		t.Fatalf("status=%d calls=%d ledger rows=%d body=%q, want 400 without image data", rec.Code, provider.calls, ledger.rows, rec.Body.String())
	}
}

func TestChatStreamNamesUnsupportedChatImages(t *testing.T) {
	provider := &countingStream{}
	d := app.Dispatch{
		Routes:  fixedChatRoute{route: domain.Route{Name: "draft", Capability: domain.CapChat, Links: []domain.Link{{Position: 1, Account: domain.Account{ID: "a", Adapter: "recording", CredentialRef: "house", House: true}, Model: "text-only"}}}},
		Secrets: fixedChatSecrets{},
		Prices:  noVisionPrices{},
		Stream:  map[string]app.StreamChatter{"recording": provider},
	}
	for _, tc := range []struct {
		name, source string
		status       int
		want         string
	}{
		{"chat", "chat", http.StatusOK, `{"error":{"failure_class":"unsupported_input","model":"text-only","message":"the model cannot read the input"}}` + "\n"},
		{"task", "task", http.StatusBadRequest, "Model text-only does not accept image input.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			Handler{Dispatch: d}.Mount(mux)
			body := `{"route":"draft","source":"` + tc.source + `","source_id":"018f3b2c-7a10-7c4a-8e11-0000000000a1","user_id":"018f3b2c-7a10-7c4a-8e11-0000000000a1","messages":[{"role":"user","parts":[{"kind":"image","mime_type":"image/png","data":"cG5n"}]}]}`
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, PathChatStream, strings.NewReader(body)))
			if rec.Code != tc.status || rec.Body.String() != tc.want || provider.calls != 0 {
				t.Fatalf("%s unsupported image = status %d body %q calls %d, want %d %q and no model call", tc.name, rec.Code, rec.Body.String(), provider.calls, tc.status, tc.want)
			}
		})
	}
}

func TestChatStreamMissingSetupIsAFrameForChatOnly(t *testing.T) {
	const account = "018f3b2c-7a10-7c4a-8e11-0000000000b1"
	routeErr := domain.WithRouteError(domain.ErrNoRoute, "gateway: no route ghost")
	linkErr := domain.WithRouteError(domain.ErrNoLink, "gateway: ghost cannot use "+account)
	const noModel = `{"error":{"failure_class":"no_model","model":"","message":"no usable model yet"}}` + "\n"
	const noRoute = `{"error":{"failure_class":"no_route","model":"","message":"the chosen route does not exist"}}` + "\n"
	for _, tc := range []struct {
		name, fields string
		err          error
		status       int
		body         string
	}{
		{"explicit chat route", `"source":"chat"`, routeErr, http.StatusOK, noRoute},
		{"implicit chat route", `"source":"chat","default_route":true`, routeErr, http.StatusOK, noModel},
		{"chat route without a usable link", `"source":"chat"`, linkErr, http.StatusOK, noModel},
		{"task route", `"source":"task"`, routeErr, http.StatusBadRequest, routeErr.Error() + "\n"},
		{"task route without a usable link", `"source":"task"`, linkErr, http.StatusBadRequest, linkErr.Error() + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := app.Dispatch{Routes: missingChatRoute{tc.err}, Accounts: noChatAccounts{}}
			rec := postChatStream(d, tc.fields)
			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("status=%d body=%q, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.body)
			}
			if tc.status == http.StatusOK {
				if got := rec.Header().Get("Content-Type"); got != "application/x-ndjson" {
					t.Fatalf("content type=%q", got)
				}
				if strings.Contains(rec.Body.String(), "ghost") || strings.Contains(rec.Body.String(), account) {
					t.Fatalf("frame exposes lookup details: %s", rec.Body.String())
				}
			}
		})
	}
}

type countChatAccounts struct{ calls *int }

func (c countChatAccounts) ChatAccounts(context.Context, string, []string) ([]domain.Provider, error) {
	*c.calls++
	return nil, nil
}

type countRoutes struct{ calls *int }

func (c countRoutes) ByName(context.Context, string) (domain.Route, error) {
	*c.calls++
	return domain.Route{}, domain.WithRouteError(domain.ErrNoRoute, "gateway: no route ghost")
}

func TestChatStreamTaskDefaultRouteNeedsAClaimToken(t *testing.T) {
	const (
		task  = `"source":"task","source_id":"018f3b2c-7a10-7c4a-8e11-0000000000c1"`
		claim = `"claim_token":"018f3b2c-7a10-7c4a-8e11-0000000000d1"`
		route = `"route_id":"018f3b2c-7a10-7c4a-8e11-0000000000e1"`
		pin   = `"pin":{"account_id":"018f3b2c-7a10-7c4a-8e11-0000000000b1","model":"m"}`
	)
	const refused = "Use a valid task default route call.\n"
	const storedRefused = "Use a valid stored chat choice.\n"
	for _, tc := range []struct {
		name, fields, body string
		accounts           int
	}{
		// Accepted: the missing install route is served from the owner's
		// accounts, which here are none, so the call ends with no link.
		{"default route with a claim token", task + `,` + claim + `,"default_route":true`, "gateway: no usable chat model for this person\n", 1},
		{"default route without a claim token", task + `,"default_route":true`, refused, 0},
		{"default route without a source id", `"source":"task",` + claim + `,"default_route":true`, "Use a valid claim token for a task source.\n", 0},
		{"default route with a credential ref", task + `,` + claim + `,"default_route":true,"credential_ref":"byok"`, refused, 0},
		{"stored route without a claim token", task + `,"default_route":true,"stored":true,` + route, storedRefused, 0},
		{"stored model without a claim token", task + `,"default_route":true,"stored":true,` + pin, storedRefused, 0},
		{"stored model with a credential ref", task + `,` + claim + `,"default_route":true,"stored":true,"credential_ref":"byok",` + pin, storedRefused, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var accounts, routes int
			d := app.Dispatch{Routes: countRoutes{&routes}, Accounts: countChatAccounts{&accounts}}
			rec := postChatStream(d, tc.fields)
			if rec.Code != http.StatusBadRequest || rec.Body.String() != tc.body || accounts != tc.accounts {
				t.Fatalf("status=%d body=%q accounts=%d, want 400 %q accounts=%d", rec.Code, rec.Body.String(), accounts, tc.body, tc.accounts)
			}
			if tc.accounts == 0 && routes != 0 {
				t.Fatalf("refused call looked up a route %d times", routes)
			}
		})
	}
	t.Run("default route without a claim token on the unary path", func(t *testing.T) {
		var routes int
		mux := http.NewServeMux()
		Handler{Dispatch: app.Dispatch{Routes: countRoutes{&routes}}}.Mount(mux)
		body := `{"route":"ghost","prompt":"hi","user_id":"018f3b2c-7a10-7c4a-8e11-0000000000a1",` + task + `,"default_route":true}`
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, PathChat, strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || rec.Body.String() != refused || routes != 0 {
			t.Fatalf("status=%d body=%q routes=%d", rec.Code, rec.Body.String(), routes)
		}
	})
	t.Run("stored choice on the unary path", func(t *testing.T) {
		var routes int
		mux := http.NewServeMux()
		Handler{Dispatch: app.Dispatch{Routes: countRoutes{&routes}}}.Mount(mux)
		body := `{"route":"ghost","prompt":"hi","user_id":"018f3b2c-7a10-7c4a-8e11-0000000000a1",` + task + `,` + claim + `,"default_route":true,"stored":true,` + route + `}`
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, PathChat, strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || rec.Body.String() != storedRefused || routes != 0 {
			t.Fatalf("status=%d body=%q routes=%d", rec.Code, rec.Body.String(), routes)
		}
	})
}

func TestFailDispatchLogsOnlySourceStatusAndCause(t *testing.T) {
	const secret = "sk-test-123"
	for _, tc := range []struct {
		name  string
		err   error
		cause string
	}{
		{"provider error", errors.New("provider said " + secret), "other"},
		{"no route", fmt.Errorf("route lookup: %w", domain.ErrNoRoute), "no_route"},
		{"no link", fmt.Errorf("link lookup: %w", domain.ErrNoLink), "no_link"},
		{"nil logger", errors.New("provider said " + secret), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := Handler{Dispatch: app.Dispatch{Routes: missingChatRoute{tc.err}}}
			if tc.cause != "" {
				h.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			}
			mux := http.NewServeMux()
			h.Mount(mux)
			const body = `{"route":"ghost","prompt":"hi","source":"task","user_id":"018f3b2c-7a10-7c4a-8e11-0000000000a1"}`
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, PathChatStream, strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if tc.cause == "" {
				return
			}
			var record map[string]any
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("expected one JSON log record, got %q: %v", logs.String(), err)
			}
			if len(record) != 6 || record["time"] == nil || record["level"] != "WARN" ||
				record["msg"] != "gateway call refused" || record["source"] != "task" ||
				record["status"] != float64(400) || record["cause"] != tc.cause || strings.Contains(logs.String(), secret) {
				t.Fatalf("refusal log = %s", logs.String())
			}
		})
	}
}
