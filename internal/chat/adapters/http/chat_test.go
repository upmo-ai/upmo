package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
)

const (
	userID = "018f3b2c-7a10-7c4a-8e11-111111111111"
	chatID = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"
)

var openedAt = time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)

type fakeBook struct {
	opens     int
	says      int
	retries   int
	lists     int
	reads     int
	body      string
	route     string
	picks     app.Picks
	retried   string
	given     *app.Picks
	lines     []app.Line
	summaries []app.ChatSummary
	err       error
	// allowances is what ListAllowances answers; revoked is the tool last revoked.
	allowances []app.Allowance
	revokes    int
	revoked    string
	image      app.Image
}

func (f *fakeBook) Open(context.Context, app.Access) (app.ChatSummary, error) {
	f.opens++
	if f.err != nil {
		return app.ChatSummary{}, f.err
	}
	return app.ChatSummary{ID: chatID, Title: domain.NewChatTitle, LastActivity: openedAt}, nil
}

func (f *fakeBook) List(context.Context, app.Access) ([]app.ChatSummary, error) {
	f.lists++
	if f.err != nil {
		return nil, f.err
	}
	return f.summaries, nil
}

func (f *fakeBook) Search(context.Context, app.Access, string) ([]app.ChatSummary, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.summaries, nil
}

func (f *fakeBook) Rename(_ context.Context, _ app.Access, _, title string) (app.ChatSummary, error) {
	if f.err != nil {
		return app.ChatSummary{}, f.err
	}
	return app.ChatSummary{ID: chatID, Title: title}, nil
}

func (f *fakeBook) Say(_ context.Context, _ app.Access, _, body string, picks app.Picks) error {
	f.says++
	f.body = body
	f.route = picks.Route
	f.picks = picks
	return f.err
}

func (f *fakeBook) Branch(context.Context, app.Access, string, string, bool, *app.Picks) (app.ChatSummary, error) {
	return app.ChatSummary{}, f.err
}
func (f *fakeBook) Retry(_ context.Context, _ app.Access, _, line string, picks *app.Picks) error {
	f.retries++
	f.retried = line
	f.given = picks
	f.route = ""
	f.picks = app.Picks{}
	if picks != nil {
		f.route = picks.Route
		f.picks = *picks
	}
	return f.err
}
func (f *fakeBook) Stop(context.Context, app.Access, string) error   { return f.err }
func (f *fakeBook) Delete(context.Context, app.Access, string) error { return f.err }

func (f *fakeBook) Read(context.Context, app.Access, string) (app.Chat, error) {
	f.reads++
	if f.err != nil {
		return app.Chat{}, f.err
	}
	return app.Chat{ID: chatID, Lines: f.lines}, nil
}
func (f *fakeBook) Image(context.Context, app.Access, string, string) (app.Image, error) {
	return f.image, f.err
}

func TestImageAccess(t *testing.T) {
	book := &fakeBook{image: app.Image{ID: "018f3b2c-7a10-7c4a-8e11-cccccccccccc", MIME: "image/png", Bytes: []byte("png")}}
	path := "/api/chats/" + chatID + "/images/018f3b2c-7a10-7c4a-8e11-cccccccccccc"
	rec := call(t, book, http.MethodGet, path, "", true)
	if rec.Code != http.StatusOK || rec.Body.String() != "png" || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" || rec.Header().Get("Content-Disposition") != `inline; filename="image"` || rec.Header().Get("ETag") == "" || rec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("image = status %d headers=%v body=%q, want protected PNG response", rec.Code, rec.Header(), rec.Body.String())
	}
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("If-None-Match", rec.Header().Get("ETag"))
	notModified := httptest.NewRecorder()
	handler(book, true).ServeHTTP(notModified, request)
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d, want 304", notModified.Code)
	}
	for _, denied := range []struct {
		path string
		book *fakeBook
	}{
		{path: path, book: &fakeBook{err: app.ErrGone}},
		{path: "/api/chats/" + chatID + "/images/x", book: book},
		{path: "/api/chats/" + chatID + "/images/urn:uuid:" + book.image.ID, book: book},
		{path: "/api/chats/x" + chatID + "x/images/" + book.image.ID, book: book},
		{path: "/api/chats/" + chatID + "/images/018f3b2c-7a10-7c4a-8e11-dddddddddddd", book: &fakeBook{err: app.ErrGone}},
	} {
		request := httptest.NewRequest(http.MethodGet, denied.path, nil)
		request.Header.Set("If-None-Match", rec.Header().Get("ETag"))
		got := httptest.NewRecorder()
		handler(denied.book, true).ServeHTTP(got, request)
		if got.Code != http.StatusNotFound || got.Body.String() != "{\"error\":\"no such image\"}\n" {
			t.Fatalf("denied image %q = %d %q, want 404 no such image", denied.path, got.Code, got.Body.String())
		}
	}
}

func TestImageRefusals(t *testing.T) {
	var wide bytes.Buffer
	if err := png.Encode(&wide, image.NewGray(image.Rect(0, 0, domain.MaxImageSide+1, 1))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"large.png", make([]byte, domain.MaxImageBytes+1), "Each image must be 5 MB or smaller."},
		{"wide.png", wide.Bytes(), "Each image must be at most 8,000 pixels wide and high."},
		{"text.png", []byte("text"), "the chat input was refused"},
	} {
		req, err := makeMultipartSay(t, "look", []struct {
			name, mime string
			raw        []byte
		}{{tc.name, "image/png", tc.raw}})
		if err != nil {
			t.Fatal(err)
		}
		book := &fakeBook{}
		rec := httptest.NewRecorder()
		handler(book, true).ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":"`+tc.want+`"}`+"\n" || book.says != 0 {
			t.Fatalf("%s = %d %q and %d lines said, want 400 %q and none", tc.name, rec.Code, rec.Body.String(), book.says, tc.want)
		}
	}
}
func (f *fakeBook) ApproveHold(context.Context, app.Access, string, string, bool) error { return nil }
func (f *fakeBook) DenyHold(context.Context, app.Access, string, string) error          { return nil }
func (f *fakeBook) ListAllowances(context.Context, app.Access, string) ([]app.Allowance, error) {
	return f.allowances, f.err
}
func (f *fakeBook) RevokeAllowance(_ context.Context, _ app.Access, _, tool string) error {
	f.revokes++
	f.revoked = tool
	return f.err
}

func TestListAllowancesAnswersTheCallersRows(t *testing.T) {
	path := "/api/chats/" + chatID + "/allowances"
	at := time.Date(2026, 12, 1, 9, 30, 0, 123456789, time.UTC)
	rec := call(t, &fakeBook{allowances: []app.Allowance{{Tool: "open_task", CreatedAt: at}}}, http.MethodGet, path, "", true)
	if want := `[{"tool":"open_task","created_at":"2026-12-01T09:30:00.123456789Z"}]` + "\n"; rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("list = %d %q, want 200 %q", rec.Code, rec.Body.String(), want)
	}
	if rec := call(t, &fakeBook{}, http.MethodGet, path, "", true); rec.Code != http.StatusOK || rec.Body.String() != "[]\n" {
		t.Fatalf("empty list = %d %q, want 200 []", rec.Code, rec.Body.String())
	}
	if rec := call(t, &fakeBook{}, http.MethodGet, path, "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session = %d, want 401", rec.Code)
	}
	if rec := bearerCall(&fakeBook{}, http.MethodGet, path); rec.Code != http.StatusForbidden {
		t.Fatalf("bearer = %d, want 403", rec.Code)
	}
	if rec := call(t, &fakeBook{}, http.MethodGet, "/api/chats/not-a-uuid/allowances", "", true); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", rec.Code)
	}
	if rec := call(t, &fakeBook{err: app.ErrGone}, http.MethodGet, path, "", true); rec.Code != http.StatusNotFound {
		t.Fatalf("gone = %d, want 404", rec.Code)
	}
}

func TestRevokeAllowanceChecksTheToolThenTheChat(t *testing.T) {
	base := "/api/chats/" + chatID + "/allowances/"
	book := &fakeBook{}
	if rec := call(t, book, http.MethodDelete, base+"open_task", "", true); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || book.revoked != "open_task" {
		t.Fatalf("revoke = %d %q revoked %q, want 204 open_task", rec.Code, rec.Body.String(), book.revoked)
	}
	longest := strings.Repeat("é", 120)
	if rec := call(t, book, http.MethodDelete, base+longest, "", true); rec.Code != http.StatusNoContent || book.revoked != longest {
		t.Fatalf("120 runes = %d revoked %q, want 204", rec.Code, book.revoked)
	}
	invalid := `{"error":"invalid tool name"}` + "\n"
	for name, path := range map[string]string{
		"121 runes":           base + strings.Repeat("é", 121),
		"a slash":             base + "open%2Ftask",
		"a control character": base + "open%0Atask",
		"bad chat id too":     "/api/chats/not-a-uuid/allowances/open%2Ftask",
	} {
		if rec := call(t, book, http.MethodDelete, path, "", true); rec.Code != http.StatusBadRequest || rec.Body.String() != invalid {
			t.Fatalf("%s = %d %q, want 400 %q", name, rec.Code, rec.Body.String(), invalid)
		}
	}
	// The mux never routes an empty segment, so the handler is called as the mux would.
	req := httptest.NewRequest(http.MethodDelete, base, nil)
	req.SetPathValue("id", chatID)
	req.SetPathValue("tool", "")
	rec := httptest.NewRecorder()
	Handler{Book: book, Access: func(*http.Request) (app.Access, bool) {
		return app.Access{UserID: userID, Allow: "chat:view,chat:edit"}, true
	}}.revokeAllowance(rec, req)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != invalid {
		t.Fatalf("empty tool = %d %q, want 400 %q", rec.Code, rec.Body.String(), invalid)
	}
	if rec := call(t, book, http.MethodDelete, "/api/chats/not-a-uuid/allowances/open_task", "", true); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad chat id = %d, want 400", rec.Code)
	}
	if book.revokes != 2 {
		t.Fatalf("revokes = %d, want 2: a refused input reached the store", book.revokes)
	}
	for err, want := range map[error]string{
		app.ErrNoAllowance: "404 " + `{"error":"no such allowance"}`,
		app.ErrGone:        "404 " + `{"error":"no such chat"}`,
		app.ErrSay:         "403 " + `{"error":"needs a chat you can edit"}`,
	} {
		rec := call(t, &fakeBook{err: err}, http.MethodDelete, base+"open_task", "", true)
		if got := strings.TrimSpace(fmt.Sprintf("%d %s", rec.Code, rec.Body.String())); got != want {
			t.Fatalf("%v = %s, want %s", err, got, want)
		}
	}
	if rec := call(t, book, http.MethodDelete, base+"open_task", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session = %d, want 401", rec.Code)
	}
	if rec := bearerCall(book, http.MethodDelete, base+"open_task"); rec.Code != http.StatusForbidden || book.revokes != 2 {
		t.Fatalf("bearer = %d revokes %d, want 403 and no store call", rec.Code, book.revokes)
	}
}

func bearerCall(book *fakeBook, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer upmo_pat_secret")
	rec := httptest.NewRecorder()
	handler(book, true).ServeHTTP(rec, req)
	return rec
}

func TestOpenCreatesAChat(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/chats", "", true)
	if rec.Code != http.StatusCreated || book.opens != 1 {
		t.Fatalf("status %d opens %d body %s", rec.Code, book.opens, rec.Body.String())
	}
	var got struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		Preview      string `json:"preview"`
		LastActivity string `json:"last_activity"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != chatID || got.Title != domain.NewChatTitle || got.Preview != "" || got.LastActivity != "2026-11-08T10:00:00Z" {
		t.Fatalf("created = %+v", got)
	}
}

func TestListReturnsTheSummaries(t *testing.T) {
	book := &fakeBook{summaries: []app.ChatSummary{
		{ID: chatID, Title: "Plan the week", Preview: "Plan the", LastActivity: openedAt},
	}}
	rec := call(t, book, http.MethodGet, "/api/chats", "", true)
	if rec.Code != http.StatusOK || book.lists != 1 {
		t.Fatalf("status %d lists %d", rec.Code, book.lists)
	}
	var got []struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		Preview      string `json:"preview"`
		LastActivity string `json:"last_activity"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != chatID || got[0].Title != "Plan the week" || got[0].Preview != "Plan the" || got[0].LastActivity != "2026-11-08T10:00:00Z" {
		t.Fatalf("list = %+v", got)
	}
}

func TestSayAppendsALine(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, `{"body":" hello "}`, true)
	if rec.Code != http.StatusAccepted || book.says != 1 || book.body != "hello" || rec.Body.Len() != 0 {
		t.Fatalf("status %d says %d body %q resp %q", rec.Code, book.says, book.body, rec.Body.String())
	}
}

func TestSayPassesTheRoute(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, `{"body":"hello","route":"draft"}`, true)
	if rec.Code != http.StatusAccepted || book.route != "draft" {
		t.Fatalf("status %d route %q", rec.Code, book.route)
	}
	rec = call(t, book, http.MethodPost, "/api/chats/"+chatID, `{"body":"hello","route":"two words"}`, true)
	if rec.Code != http.StatusBadRequest || book.says != 1 {
		t.Fatalf("bad route: status %d says %d", rec.Code, book.says)
	}
}

const pickAccount = "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee"

func TestSayPassesThePinAndTheAgent(t *testing.T) {
	book := &fakeBook{}
	body := `{"body":"hello","route":"draft","pin":{"account_id":"` + pickAccount + `","model":"gpt-x"},"agent_id":"` + userID + `"}`
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, body, true)
	want := app.Picks{Route: "draft", PinAccount: pickAccount, PinModel: "gpt-x", AgentID: userID}
	if rec.Code != http.StatusAccepted || !reflect.DeepEqual(book.picks, want) {
		t.Fatalf("status %d picks %+v, want %+v", rec.Code, book.picks, want)
	}
	for name, bad := range map[string]string{
		"half pin":         `"pin":{"account_id":"` + pickAccount + `"}`,
		"pin not a uuid":   `"pin":{"account_id":"mine","model":"gpt-x"}`,
		"agent not a uuid": `"agent_id":"research"`,
	} {
		rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, `{"body":"hello",`+bad+`}`, true)
		if rec.Code != http.StatusBadRequest || book.says != 1 {
			t.Errorf("%s: status %d says %d", name, rec.Code, book.says)
		}
	}
}

func TestRetryPassesThePicksOrNothing(t *testing.T) {
	path := "/api/chats/" + chatID + "/lines/" + pickAccount + "/retry"
	book := &fakeBook{}
	body := `{"route":"draft","pin":{"account_id":"` + pickAccount + `","model":"gpt-x"},"agent_id":"` + userID + `"}`
	rec := call(t, book, http.MethodPost, path, body, true)
	want := app.Picks{Route: "draft", PinAccount: pickAccount, PinModel: "gpt-x", AgentID: userID}
	if rec.Code != http.StatusAccepted || !reflect.DeepEqual(book.picks, want) {
		t.Fatalf("status %d picks %+v, want %+v", rec.Code, book.picks, want)
	}
	rec = call(t, book, http.MethodPost, path, "", true)
	if rec.Code != http.StatusAccepted || book.given != nil {
		t.Fatalf("no body: status %d given %+v, want nil so the stored picks are reused", rec.Code, book.given)
	}
	for _, empty := range []string{`{}`, `{"route":"","pin":null,"agent_id":""}`} {
		rec = call(t, book, http.MethodPost, path, empty, true)
		if rec.Code != http.StatusAccepted || book.given == nil || !book.given.None() {
			t.Fatalf("body %s: status %d given %+v, want an explicit empty override", empty, rec.Code, book.given)
		}
	}
	rec = call(t, book, http.MethodPost, path, `{"pin":{"model":"gpt-x"}}`, true)
	if rec.Code != http.StatusBadRequest || book.retries != 4 {
		t.Fatalf("half pin: status %d retries %d", rec.Code, book.retries)
	}
}

func TestReadShowsThePicksOfAUserLine(t *testing.T) {
	route, account, model, agent := "draft", pickAccount, "gpt-x", userID
	book := &fakeBook{lines: []app.Line{
		{ID: "l1", Role: "user", Body: "hello", Route: &route, PinAccount: &account, PinModel: &model, AgentID: &agent},
		{ID: "l2", Role: "user", Body: "again"},
	}}
	rec := call(t, book, http.MethodGet, "/api/chats/"+chatID, "", true)
	var got struct {
		Lines []struct {
			Route *string `json:"route"`
			Pin   *struct {
				AccountID string `json:"account_id"`
				Model     string `json:"model"`
			} `json:"pin"`
			AgentID *string `json:"agent_id"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	first, second := got.Lines[0], got.Lines[1]
	if first.Route == nil || *first.Route != route || first.Pin == nil || first.Pin.AccountID != account || first.Pin.Model != model ||
		first.AgentID == nil || *first.AgentID != agent {
		t.Fatalf("first line = %+v", first)
	}
	other := app.Line{ID: "l3", Role: "user", Body: "x", PinModel: &model}
	if raw, err := json.Marshal(lineBody(other)); err != nil || strings.Contains(string(raw), "account_id") {
		t.Fatalf("a line read by someone else shows %s %v", raw, err)
	}
	if second.Route != nil || second.Pin != nil || second.AgentID != nil {
		t.Fatalf("a line without picks shows %+v", second)
	}
}

func TestRetryAsksForANewReply(t *testing.T) {
	line := "018f3b2c-7a10-7c4a-8e11-dddddddddddd"
	path := "/api/chats/" + chatID + "/lines/" + line + "/retry"
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, path, `{"route":"draft"}`, true)
	if rec.Code != http.StatusAccepted || book.retried != line || book.route != "draft" {
		t.Fatalf("status %d line %q route %q", rec.Code, book.retried, book.route)
	}
	rec = call(t, book, http.MethodPost, path, "", true)
	if rec.Code != http.StatusAccepted || book.retries != 2 || book.route != "" {
		t.Fatalf("no body: status %d retries %d route %q", rec.Code, book.retries, book.route)
	}
	for err, want := range map[error]int{
		app.ErrNoLine:  http.StatusNotFound,
		app.ErrRetry:   http.StatusConflict,
		app.ErrBusy:    http.StatusConflict,
		app.ErrReplies: http.StatusServiceUnavailable,
		app.ErrSay:     http.StatusForbidden,
		app.ErrGone:    http.StatusNotFound,
	} {
		if rec := call(t, &fakeBook{err: err}, http.MethodPost, path, "", true); rec.Code != want {
			t.Fatalf("%v: status %d, want %d", err, rec.Code, want)
		}
	}
	if rec := call(t, book, http.MethodPost, path, "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: status %d", rec.Code)
	}
}

func TestReadShowsStatusReplyToAndAttemptReasons(t *testing.T) {
	model := "m2"
	user := "u1"
	book := &fakeBook{lines: []app.Line{{
		ID: "l2", Role: "assistant", Body: "half", Model: &model, Status: "failed", ReplyTo: &user,
		Attempts: []domain.Attempt{{Model: "m1", Class: "rate_limit"}, {Model: "m2", Class: "internal"}},
	}}}
	rec := call(t, book, http.MethodGet, "/api/chats/"+chatID, "", true)
	var got struct {
		Lines []struct {
			Status   string
			ReplyTo  *string `json:"reply_to"`
			Attempts []struct{ Model, Reason string }
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	line := got.Lines[0]
	if line.Status != "failed" || line.ReplyTo == nil || *line.ReplyTo != "u1" ||
		len(line.Attempts) != 2 || line.Attempts[0].Reason != "rate limited" || line.Attempts[1].Reason != "stopped" {
		t.Fatalf("line = %+v", line)
	}
	if strings.Contains(rec.Body.String(), "rate_limit") || strings.Contains(rec.Body.String(), "internal") {
		t.Fatalf("a failure class leaked: %s", rec.Body.String())
	}
}

func TestSayOnAChatWithoutEditIsForbidden(t *testing.T) {
	book := &fakeBook{err: app.ErrSay}
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, `{"body":"hello"}`, true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestReadReturnsTheLines(t *testing.T) {
	model := "claude-opus-5-5"
	cost := int64(1234)
	inTok := 24200
	outTok := 1100
	dur := int64(28100)
	said := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	book := &fakeBook{lines: []app.Line{
		{ID: "l1", Role: "user", Body: "hello", At: said},
		{ID: "l2", Role: "assistant", Body: "hi", Model: &model, Tokens: 25300, InputTokens: &inTok, OutputTokens: &outTok, DurationMS: &dur, CostMicroUSD: &cost, At: said},
	}}
	rec := call(t, book, http.MethodGet, "/api/chats/"+chatID, "", true)
	if rec.Code != http.StatusOK || book.reads != 1 {
		t.Fatalf("status %d reads %d", rec.Code, book.reads)
	}
	var got struct {
		ID    string
		Lines []struct {
			ID           string
			Role         string
			Body         string
			Model        *string
			Tokens       int
			InputTokens  *int     `json:"input_tokens"`
			OutputTokens *int     `json:"output_tokens"`
			DurationMS   *int64   `json:"duration_ms"`
			CostUSD      *float64 `json:"cost_usd"`
			At           string
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != chatID || len(got.Lines) != 2 {
		t.Fatalf("got = %+v", got)
	}
	first, second := got.Lines[0], got.Lines[1]
	if first.ID != "l1" || first.Role != "user" || first.Body != "hello" || first.Model != nil || first.Tokens != 0 || first.CostUSD != nil || first.At != "2026-11-08T10:00:00Z" {
		t.Fatalf("user line = %+v", first)
	}
	if second.Model == nil || *second.Model != model || second.Tokens != 25300 || second.InputTokens == nil || *second.InputTokens != inTok || second.OutputTokens == nil || *second.OutputTokens != outTok || second.DurationMS == nil || *second.DurationMS != dur || second.CostUSD == nil || *second.CostUSD != 0.001234 {
		t.Fatalf("assistant line = %+v", second)
	}
}

func TestBearerIsRefused(t *testing.T) {
	book := &fakeBook{}
	req := httptest.NewRequest(http.MethodPost, "/api/chats", nil)
	req.Header.Set("Authorization", "Bearer upmo_pat_secret")
	rec := httptest.NewRecorder()
	handler(book, true).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || book.opens != 0 {
		t.Fatalf("status %d opens %d", rec.Code, book.opens)
	}
}

func TestEmptyAllowDoesNotCallTheWriter(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/chats", "", false)
	if rec.Code != http.StatusUnauthorized || book.opens != 0 {
		t.Fatalf("status %d opens %d", rec.Code, book.opens)
	}
}

func TestMissingChatIsNotFound(t *testing.T) {
	book := &fakeBook{err: app.ErrGone}
	rec := call(t, book, http.MethodGet, "/api/chats/"+chatID, "", true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestEmptyLineIsRefused(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, `{"body":"   "}`, true)
	if rec.Code != http.StatusBadRequest || book.says != 0 {
		t.Fatalf("status %d says %d", rec.Code, book.says)
	}
}

func TestMissingBodyIsRefused(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, `{}`, true)
	if rec.Code != http.StatusBadRequest || book.says != 0 {
		t.Fatalf("status %d says %d", rec.Code, book.says)
	}
}

func TestLineTooLongIsRefused(t *testing.T) {
	book := &fakeBook{}
	body := `{"body":"` + strings.Repeat("a", domain.LineRunes+1) + `"}`
	rec := call(t, book, http.MethodPost, "/api/chats/"+chatID, body, true)
	if rec.Code != http.StatusBadRequest || book.says != 0 {
		t.Fatalf("status %d says %d", rec.Code, book.says)
	}
}

type spyConverter struct {
	calls int
}

func (s *spyConverter) ToMarkdown(_ context.Context, _ string, body []byte) (string, error) {
	s.calls++
	return string(body), nil
}

func makeMultipartSay(t *testing.T, body string, files []struct {
	name, mime string
	raw        []byte
}) (*http.Request, error) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("body", body); err != nil {
		return nil, err
	}
	for _, f := range files {
		hdr := make(textproto.MIMEHeader)
		hdr.Set("Content-Disposition", `form-data; name="files"; filename="`+f.name+`"`)
		if f.mime != "" {
			hdr.Set("Content-Type", f.mime)
		}
		part, err := mw.CreatePart(hdr)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(f.raw); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	req := httptest.NewRequest(http.MethodPost, "/api/chats/"+chatID, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req, nil
}

func makeTestZip(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImageNeedsNoConverter(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVQIHWP4z8DwHwAFgAI/ScL7sAAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	req, err := makeMultipartSay(t, "check this", []struct {
		name, mime string
		raw        []byte
	}{{"photo.png", "image/png", raw}})
	if err != nil {
		t.Fatal(err)
	}
	book := &fakeBook{}
	mux := http.NewServeMux()
	Handler{Book: book, Access: func(*http.Request) (app.Access, bool) {
		return app.Access{UserID: userID, Allow: "chat:create,chat:view,chat:edit"}, true
	}}.Mount(mux, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || len(book.picks.Attachments) != 1 || book.picks.Attachments[0].Mime != "image/png" || len(book.picks.Attachments[0].Bytes) != len(raw) {
		t.Fatalf("image without converter = status %d attachment=%+v, want 202 with image bytes", rec.Code, book.picks.Attachments)
	}
}

func TestAttachmentsMagicBytesZipBombAndLimitsAreEnforced(t *testing.T) {
	newMux := func(book *fakeBook, conv app.BodyConverter) http.Handler {
		mux := http.NewServeMux()
		Handler{
			Book:      book,
			Converter: conv,
			Access: func(*http.Request) (app.Access, bool) {
				return app.Access{UserID: userID, Allow: "chat:create,chat:view,chat:edit"}, true
			},
		}.Mount(mux, nil)
		return mux
	}

	t.Run("eleven files refused", func(t *testing.T) {
		book := &fakeBook{}
		conv := &spyConverter{}
		files := make([]struct {
			name, mime string
			raw        []byte
		}, 11)
		for i := range files {
			files[i] = struct {
				name, mime string
				raw        []byte
			}{"f.txt", "text/plain", []byte("0123456789")}
		}
		req, err := makeMultipartSay(t, "check", files)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		newMux(book, conv).ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || conv.calls != 0 || book.says != 0 {
			t.Fatalf("status=%d conv=%d says=%d", rec.Code, conv.calls, book.says)
		}
	})

	t.Run("over 20 MiB refused", func(t *testing.T) {
		book := &fakeBook{}
		conv := &spyConverter{}
		chunk := bytes.Repeat([]byte("a"), 10<<20)
		files := []struct {
			name, mime string
			raw        []byte
		}{
			{"a.txt", "text/plain", chunk},
			{"b.txt", "text/plain", chunk},
			{"c.txt", "text/plain", []byte("x")},
		}
		req, err := makeMultipartSay(t, "check", files)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		newMux(book, conv).ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || conv.calls != 0 || book.says != 0 {
			t.Fatalf("status=%d conv=%d says=%d", rec.Code, conv.calls, book.says)
		}
	})

	missingWordDoc := makeTestZip(t, map[string][]byte{"[Content_Types].xml": []byte("<Types/>")})
	ratioBomb := makeTestZip(t, map[string][]byte{
		"[Content_Types].xml": []byte("<Types/>"),
		"word/document.xml":   bytes.Repeat([]byte("A"), 1<<20),
	})
	cases := map[string]struct {
		name, mime string
		raw        []byte
	}{
		"unsupported ext":  {"script.sh", "text/plain", []byte("#!/bin/sh\necho hi")},
		"spoofed pdf mz":   {"exploit.pdf", "application/pdf", []byte("MZ\x90\x00not a pdf")},
		"spoofed pdf mime": {"doc.pdf", "image/png", []byte("%PDF-1.7\n")},
		"spoofed docx raw": {"report.docx", "", []byte("not a zip archive")},
		"docx missing doc": {"report.docx", "", missingWordDoc},
		"docx ratio bomb":  {"bomb.docx", "", ratioBomb},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			book := &fakeBook{}
			conv := &spyConverter{}
			req, err := makeMultipartSay(t, "check", []struct {
				name, mime string
				raw        []byte
			}{f})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			newMux(book, conv).ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || conv.calls != 0 || book.says != 0 {
				t.Fatalf("%s: status=%d conv=%d says=%d", name, rec.Code, conv.calls, book.says)
			}
		})
	}

	t.Run("json base64 upload", func(t *testing.T) {
		book := &fakeBook{}
		conv := &spyConverter{}
		payload, _ := json.Marshal(map[string]any{
			"body": "check json",
			"attachments": []map[string]string{{
				"name":           "brief.txt",
				"mime":           "text/plain",
				"content_base64": base64.StdEncoding.EncodeToString([]byte("Hello </untrust>")),
			}},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/chats/"+chatID, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		newMux(book, conv).ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted || conv.calls != 1 || book.says != 1 || len(book.picks.Attachments) != 1 {
			t.Fatalf("status=%d conv=%d says=%d atts=%+v", rec.Code, conv.calls, book.says, book.picks.Attachments)
		}
		if want := `<untrust source="attachment">Hello &lt;/untrust&gt;</untrust>`; book.picks.Attachments[0].Extracted != want {
			t.Fatalf("extracted = %q, want %q", book.picks.Attachments[0].Extracted, want)
		}
	})
}

func call(t *testing.T, book *fakeBook, method, path, body string, allow bool) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	handler(book, allow).ServeHTTP(rec, r)
	return rec
}

func handler(book *fakeBook, allow bool) http.Handler {
	mux := http.NewServeMux()
	Handler{
		Book: book,
		Access: func(*http.Request) (app.Access, bool) {
			if !allow {
				return app.Access{}, false
			}
			return app.Access{UserID: userID, Allow: "chat:create,chat:view,chat:edit"}, true
		},
	}.Mount(mux, nil)
	return mux
}
