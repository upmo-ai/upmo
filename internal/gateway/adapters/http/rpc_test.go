package httpapi

import (
	"context"
	"fmt"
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
