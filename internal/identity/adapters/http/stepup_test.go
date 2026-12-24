package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
)

// A failed passkey list at step-up options refuses without signing out and
// saves no challenge.
func TestStepUpOptionsListFailureKeepsSession(t *testing.T) {
	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	token, text, err := domain.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	user, err := domain.ParseUserID("00000000-0000-7000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	sessions := app.Service{
		Store: liveSession{hash: domain.Hash(token), row: app.Row{
			ID: "session", UserID: user, LastSeen: now, Expires: now.Add(time.Hour), SignedIn: now, Method: "passkey",
		}},
		Idle: time.Hour, MaxAge: time.Hour, Now: func() time.Time { return now },
	}
	store := &listFails{}
	handler := Passkeys{Pass: app.Passkeys{Sessions: sessions, Store: store, Ceremony: blankCeremony{}, Now: sessions.Now}}
	mux := http.NewServeMux()
	handler.Mount(mux)

	rec := request(mux, http.MethodPost, "/api/passkeys/step-up/options", text, nil)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != unauthorized {
		t.Fatalf("options = %d %q, want 400 %q", rec.Code, rec.Body.String(), unauthorized)
	}
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == CookieName {
			t.Fatalf("options set the session cookie %+v", cookie)
		}
	}
	if store.saved != 0 {
		t.Fatalf("SaveChallenge calls = %d, want 0", store.saved)
	}
}

// A failed passkey list refuses every passkey and password change with sign
// in again, keeps the session and saves no challenge.
func TestGatedRoutesRefuseWhenPasskeysCannotBeRead(t *testing.T) {
	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	token, text, err := domain.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	user, err := domain.ParseUserID("00000000-0000-7000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	sessions := app.Service{
		Store: liveSession{hash: domain.Hash(token), row: app.Row{
			ID: "session", UserID: user, LastSeen: now, Expires: now.Add(time.Hour), SignedIn: now, Method: "passkey",
		}},
		Idle: time.Hour, MaxAge: time.Hour, Now: func() time.Time { return now },
	}
	store := &listFails{}
	handler := Passkeys{
		Pass:     app.Passkeys{Sessions: sessions, Store: store, Ceremony: blankCeremony{}, Now: sessions.Now},
		Password: app.Passwords{Sessions: sessions, Store: disabledPassword{}, Now: sessions.Now},
	}
	mux := http.NewServeMux()
	handler.Mount(mux)

	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/passkeys/options", ""},
		{http.MethodPost, "/api/passkeys/finish", "{}"},
		{http.MethodDelete, "/api/passkeys/passkey", ""},
		{http.MethodPut, "/api/password", `{"password":"correct horse battery"}`},
		{http.MethodDelete, "/api/password", ""},
	} {
		rec := request(mux, route.method, route.path, text, []byte(route.body))
		if rec.Code != http.StatusForbidden || rec.Body.String() != signInAgain {
			t.Fatalf("%s %s = %d %q, want 403 %q", route.method, route.path, rec.Code, rec.Body.String(), signInAgain)
		}
		for _, cookie := range rec.Result().Cookies() {
			if cookie.Name == CookieName {
				t.Fatalf("%s %s set the session cookie %+v", route.method, route.path, cookie)
			}
		}
	}
	if store.saved != 0 {
		t.Fatalf("SaveChallenge calls = %d, want 0", store.saved)
	}
}

// listFails is an active person whose passkey list cannot be read.
type listFails struct {
	disabledPass
	saved int
}

func (*listFails) Account(context.Context, domain.UserID) (domain.Account, error) {
	return domain.Account{Handle: []byte{1}}, nil
}

func (*listFails) ListPasskeys(context.Context, domain.UserID) ([]app.PasskeyRecord, error) {
	return nil, errors.New("passkeys: connection lost")
}

func (s *listFails) SaveChallenge(context.Context, []byte, []byte, string, *domain.UserID, time.Time) error {
	s.saved++
	return nil
}

// blankCeremony answers every start with empty options.
type blankCeremony struct{}

func (blankCeremony) BeginDiscoverable([][]byte) ([]byte, []byte, error) {
	return []byte("{}"), []byte("{}"), nil
}

func (blankCeremony) FinishDiscoverable([]byte, []byte, func(credentialID, userHandle []byte) (domain.Account, error)) (domain.Account, domain.Credential, error) {
	return domain.Account{}, domain.Credential{}, errors.New("blank ceremony")
}

func (blankCeremony) BeginRegistration(domain.Account) ([]byte, []byte, error) {
	return []byte("{}"), []byte("{}"), nil
}

func (blankCeremony) FinishRegistration(domain.Account, []byte, []byte) (domain.Credential, error) {
	return domain.Credential{}, errors.New("blank ceremony")
}
