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
		{"task route", `"source":"task","default_route":true`, routeErr, http.StatusBadRequest, routeErr.Error() + "\n"},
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
