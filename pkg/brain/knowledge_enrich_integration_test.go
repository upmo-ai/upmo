//go:build integration

package brain

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	// enrichAnswer is an accepted answer of the distill route, and enrichPrefix its stored prefix.
	enrichAnswer = `{"context":"Tea rules for the Berlin office.","statements":[{"type":"requirement","text":"Order tea before Friday."}]}`
	enrichPrefix = "Tea rules for the Berlin office.\nrequirement: Order tea before Friday."
)

// always gives the same answer to every chat call.
func always(answer string) func(int) (string, domain.FailureClass) {
	return func(int) (string, domain.FailureClass) { return answer, domain.ClassOK }
}

// send makes one signed-in request and returns the id in the answer.
func (r *embRig) send(t *testing.T, who *http.Cookie, path string, body map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/knowledge/folders"+path, strings.NewReader(string(raw)))
	req.AddCookie(who)
	rec := httptest.NewRecorder()
	r.brain.Handler().ServeHTTP(rec, req)
	var got struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusCreated || got.ID == "" {
		t.Fatalf("POST %s = %d %s, want 201 with an id", path, rec.Code, rec.Body)
	}
	return got.ID
}

func (r *embRig) addFolder(t *testing.T, who *http.Cookie) string {
	t.Helper()
	return r.send(t, who, "", map[string]string{"name": "Tea"})
}

// addText adds a markdown source and returns its id.
func (r *embRig) addText(t *testing.T, who *http.Cookie, folder, body string) string {
	t.Helper()
	return r.send(t, who, "/"+folder+"/sources", map[string]string{"title": "Guide", "body": body})
}

// distillRoute replaces every route of that name with one of owner.
func (r *embRig) distillRoute(t *testing.T, owner, visibility, capability string, teams ...string) {
	t.Helper()
	r.exec(t, `DELETE FROM gateway.routes WHERE name = 'knowledge-distill'`)
	r.exec(t, `
		WITH route AS (
			INSERT INTO gateway.routes (owner_user_id, visibility, team_ids, name, capability)
			VALUES ($1::uuid, $2, $3::uuid[], 'knowledge-distill', $4) RETURNING id)
		INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
		SELECT id, 1, $5::uuid, 'old', 0 FROM route`, owner, visibility, append([]string{}, teams...), capability, embOld)
}

// during runs sql from inside a provider call.
func (r *embRig) during(t *testing.T, sql string, args ...any) {
	if _, err := r.owner.Exec(t.Context(), sql, args...); err != nil {
		t.Errorf("%s: %v", sql, err)
	}
}

type enrichedSource struct {
	Status, Run, Body string
	Revision          int
	UpdatedAt         time.Time
}

func (r *embRig) source(t *testing.T, id string) enrichedSource {
	t.Helper()
	var s enrichedSource
	if err := r.owner.QueryRow(t.Context(), `
		SELECT status, COALESCE(enrich_run::text, ''), body, revision, updated_at
		FROM knowledge.sources WHERE id = $1::uuid`, id).Scan(&s.Status, &s.Run, &s.Body, &s.Revision, &s.UpdatedAt); err != nil {
		t.Error(err)
	}
	return s
}

type enrichedChunk struct{ Prefix, Body, Heading, Model, Vector string }

func (r *embRig) chunks(t *testing.T, id string) []enrichedChunk {
	t.Helper()
	rows, err := r.owner.Query(t.Context(), `
		SELECT context_prefix, body, heading_path, embedding_model, COALESCE(embedding::text, '')
		FROM knowledge.chunks WHERE source_id = $1::uuid ORDER BY seq`, id)
	if err != nil {
		t.Error(err)
		return nil
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[enrichedChunk])
	if err != nil {
		t.Error(err)
	}
	return out
}

type enrichRow struct {
	User, Source, Run string
	FromSeq, Attempt  int
	State             string
}

func (r *embRig) enrichJobs(t *testing.T) []enrichRow {
	t.Helper()
	rows, err := r.owner.Query(t.Context(), `
		SELECT args->>'user_id', args->>'source_id', args->>'run_id', (args->>'from_seq')::int, attempt, state::text
		FROM platform.river_job WHERE kind = 'knowledge_enrich' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[enrichRow])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// enriched waits until every enrichment job is completed. It then fails
// unless the source is ready with no run and holds these prefixes.
func (r *embRig) enriched(t *testing.T, id string, prefixes ...string) []enrichRow {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		got := r.enrichJobs(t)
		if len(got) > 0 && !slices.ContainsFunc(got, func(job enrichRow) bool { return job.State != "completed" }) {
			if s := r.source(t, id); s.Status != "ready" || s.Run != "" {
				t.Errorf("source = %s run %q, want ready with no run", s.Status, s.Run)
			}
			var stored []string
			for _, chunk := range r.chunks(t, id) {
				stored = append(stored, chunk.Prefix)
			}
			if !slices.Equal(stored, prefixes) {
				t.Errorf("prefixes = %q, want %q", stored, prefixes)
			}
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs = %+v, want all completed", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// notEnriched fails unless the source is ready and nothing was queued or asked.
func (r *embRig) notEnriched(t *testing.T, id string) {
	t.Helper()
	if s := r.source(t, id); s.Status != "ready" || s.Run != "" {
		t.Errorf("source = %s run %q, want ready with no run", s.Status, s.Run)
	}
	if jobs, chats := r.enrichJobs(t), r.chatCalls(); len(jobs) != 0 || len(chats) != 0 {
		t.Errorf("jobs = %+v with %d chats, want none", jobs, len(chats))
	}
}

// chatCalls is how often each prompt was asked, in order of its first call.
func (r *embRig) chatCalls() []int {
	r.chat.mu.Lock()
	defer r.chat.mu.Unlock()
	var seen []string
	var calls []int
	for _, prompt := range r.chat.prompts {
		i := slices.Index(seen, prompt)
		if i < 0 {
			seen, calls, i = append(seen, prompt), append(calls, 0), len(seen)
		}
		calls[i]++
	}
	return calls
}

// countPrefixEmbeds counts the embed calls whose text starts with the prefix.
// Call it before the source is added.
func (r *embRig) countPrefixEmbeds() func() int {
	n := 0
	r.provider.axis = func(_, text string) int {
		if strings.HasPrefix(text, enrichPrefix) {
			n++
			return 7
		}
		return 3
	}
	return func() int {
		r.provider.mu.Lock()
		defer r.provider.mu.Unlock()
		return n
	}
}

var enrichEnding = regexp.MustCompile(`msg="knowledge enrichment ended early" .*reason=(\w+)`)

// endings fails unless the worker logged exactly these reasons.
func (r *embRig) endings(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, match := range enrichEnding.FindAllStringSubmatch(r.log.String(), -1) {
		got = append(got, match[1])
	}
	if !slices.Equal(got, want) {
		t.Errorf("logged endings = %q, want %q", got, want)
	}
}

// enrichBody is a body of n chunks, each on its own heading.
func enrichBody(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "# Part %d\n", i)
		for line := range 50 {
			fmt.Fprintf(&b, "Rule %03d of part %d is about tea. ", line, i)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// shareTea lets the member edit a folder of the manager and returns it.
func (r *embRig) shareTea(t *testing.T) string {
	t.Helper()
	folder := r.addFolder(t, r.manager)
	r.exec(t, `
		INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('folder', $1::uuid, $2::uuid, 'editor', $3::uuid)`, folder, embMember, embManager)
	return folder
}

const (
	dropShare     = `DELETE FROM identity.shares WHERE object_type = 'folder' AND user_id = $1::uuid`
	disablePerson = `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`
)

// UPM-330 1.a and 1.b.
func TestEnrichNeedsARoute(t *testing.T) {
	r := newEmbRig(t)
	r.chat.answer = always(enrichAnswer)
	folder := r.addFolder(t, r.member)
	r.notEnriched(t, r.addText(t, r.member, folder, "Ada prefers oolong tea."))
	r.distillRoute(t, embManager, "everyone", "embed")
	r.notEnriched(t, r.addText(t, r.member, folder, "Ada prefers green tea."))
}

// UPM-330 2.a.
func TestEnrichIgnoresPrivateAndTeamRoutes(t *testing.T) {
	r := newEmbRig(t)
	r.chat.answer = always(enrichAnswer)
	folder := r.addFolder(t, r.member)
	r.distillRoute(t, embMember, "private", "chat")
	r.notEnriched(t, r.addText(t, r.member, folder, "Ada prefers oolong tea."))
	var team string
	if err := r.owner.QueryRow(t.Context(), `INSERT INTO identity.teams (name) VALUES ('Tea') RETURNING id::text`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, team, embMember)
	r.distillRoute(t, embMember, "team", "chat", team)
	r.notEnriched(t, r.addText(t, r.member, folder, "Ada prefers green tea."))
}

// UPM-330 2.b.
func TestEnrichStopsWhenTheRouteGoes(t *testing.T) {
	r := newEmbRig(t)
	r.distillRoute(t, embMember, "everyone", "chat")
	r.chat.answer = func(int) (string, domain.FailureClass) {
		r.during(t, `UPDATE gateway.routes SET visibility = 'private' WHERE name = 'knowledge-distill'`)
		return enrichAnswer, domain.ClassOK
	}
	embeds := r.countPrefixEmbeds()
	id := r.addText(t, r.member, r.addFolder(t, r.member), enrichBody(2))
	r.enriched(t, id, "", "")
	if chats := r.chatCalls(); !slices.Equal(chats, []int{1}) || embeds() != 0 {
		t.Errorf("chats = %v, embeds = %d, want one and none", chats, embeds())
	}
	r.endings(t, "route")
}

// UPM-330 3.a, 10.a, 11.a and 14.a.
func TestEnrichWritesPrefixAndVector(t *testing.T) {
	r := newEmbRig(t)
	r.distillRoute(t, embManager, "everyone", "chat")
	embeds := r.countPrefixEmbeds()
	// What the run must leave alone: the events and the scout jobs.
	counts := func() (n [2]int) {
		if err := r.owner.QueryRow(t.Context(), `
			SELECT (SELECT count(*) FROM audit.pending), (SELECT count(*) FROM platform.river_job WHERE kind = 'tasks_proposal_scout')`).Scan(&n[0], &n[1]); err != nil {
			t.Error(err)
		}
		return n
	}
	var id string
	var before enrichedSource
	var chunks []enrichedChunk
	var rows [2]int
	saved := make(chan struct{})
	r.chat.answer = func(int) (string, domain.FailureClass) {
		<-saved
		before, chunks, rows = r.source(t, id), r.chunks(t, id), counts()
		return enrichAnswer, domain.ClassOK
	}
	const body = "# Tea\nAda prefers oolong tea."
	id = r.addText(t, r.member, r.addFolder(t, r.member), body)
	close(saved)
	jobs := r.enriched(t, id, enrichPrefix)
	if before.Status != "indexing" || before.Run == "" || len(chunks) != 1 || rows[1] != 1 {
		t.Fatalf("during the chat: source %+v, chunks %+v, events and scout jobs %v, want indexing, one chunk, one scout job", before, chunks, rows)
	}
	if want := []enrichRow{{embMember, id, before.Run, 0, 1, "completed"}}; !slices.Equal(jobs, want) {
		t.Errorf("jobs = %+v, want %+v", jobs, want)
	}
	if chats := r.chatCalls(); !slices.Equal(chats, []int{1}) || embeds() != 1 {
		t.Errorf("chats = %v, embeds = %d, want one each", chats, embeds())
	}
	vector := make([]string, 1024)
	for i := range vector {
		vector[i] = "0"
	}
	vector[7] = "1" // the axis of the text that starts with the prefix
	wantChunk := chunks[0]
	wantChunk.Prefix, wantChunk.Model, wantChunk.Vector = enrichPrefix, "old", "["+strings.Join(vector, ",")+"]"
	if got := r.chunks(t, id); !slices.Equal(got, []enrichedChunk{wantChunk}) || wantChunk.Body != body || wantChunk.Heading != "Tea" {
		t.Errorf("chunks = %+v, want %+v", got, wantChunk)
	}
	wantSource := before
	wantSource.Status, wantSource.Run = "ready", ""
	if got := r.source(t, id); !reflect.DeepEqual(got, wantSource) {
		t.Errorf("source = %+v, want %+v", got, wantSource)
	}
	if got := counts(); got != rows {
		t.Errorf("events and scout jobs = %v, want %v as before", got, rows)
	}
	var ledger int
	var user, source string
	if err := r.owner.QueryRow(t.Context(), `
		SELECT count(*), min(user_id::text), min(source) FROM gateway.ledger WHERE route = 'knowledge-distill'`).Scan(&ledger, &user, &source); err != nil {
		t.Fatal(err)
	}
	if ledger != 1 || user != embMember || source != "knowledge" {
		t.Errorf("chat ledger = %d rows of %s for %s, want 1 of %s for knowledge", ledger, user, source, embMember)
	}
	r.endings(t)
}

// UPM-330 4.a and 4.b.
func TestEnrichStopsWithoutAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		change  string
		endings []string
	}{
		"share removed":   {dropShare, nil},
		"viewer":          {`UPDATE identity.shares SET level = 'viewer' WHERE object_type = 'folder' AND user_id = $1::uuid`, []string{"access"}},
		"person disabled": {disablePerson, []string{"access"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEmbRig(t)
			r.distillRoute(t, embManager, "everyone", "chat")
			r.chat.answer = func(int) (string, domain.FailureClass) {
				r.during(t, tc.change, embMember)
				return enrichAnswer, domain.ClassOK
			}
			embeds := r.countPrefixEmbeds()
			id := r.addText(t, r.member, r.shareTea(t), enrichBody(2))
			r.enriched(t, id, "", "")
			if chats := r.chatCalls(); !slices.Equal(chats, []int{1}) || embeds() != 0 {
				t.Errorf("chats = %v, embeds = %d, want one and none", chats, embeds())
			}
			r.endings(t, tc.endings...)
		})
	}
}

// startRunBySQL makes a source indexing and queues its job, which has already had some attempts.
func (r *embRig) startRunBySQL(t *testing.T, id string, attempts int) {
	t.Helper()
	r.exec(t, `
		WITH run AS (
			UPDATE knowledge.sources SET status = 'indexing', enrich_run = uuidv7()
			WHERE id = $1::uuid RETURNING id, enrich_run)
		INSERT INTO platform.river_job (args, kind, queue, attempt, max_attempts)
		SELECT jsonb_build_object('user_id', $2::text, 'source_id', id, 'run_id', enrich_run, 'from_seq', 0),
		       'knowledge_enrich', 'knowledge_enrich', $3, 25
		FROM run`, id, embMember, attempts)
}

// UPM-330 4.c.
func TestRescuedJobStillEnds(t *testing.T) {
	r := newEmbRig(t)
	r.chat.answer = always(enrichAnswer)
	embeds := r.countPrefixEmbeds()
	id := r.addText(t, r.member, r.addFolder(t, r.member), "Ada prefers oolong tea.")
	r.distillRoute(t, embManager, "everyone", "chat")
	r.startRunBySQL(t, id, 5)
	if jobs := r.enriched(t, id, ""); len(jobs) != 1 || jobs[0].Attempt != 6 {
		t.Errorf("jobs = %+v, want one at attempt 6", jobs)
	}
	if chats := r.chatCalls(); len(chats) != 0 || embeds() != 0 {
		t.Errorf("chats = %v, embeds = %d, want none", chats, embeds())
	}
	r.endings(t, "tries")
}

// UPM-330 4.e.
func TestBrainWithoutAGatewayEndsRuns(t *testing.T) {
	r := newEmbRig(t)
	r.brain.Close()
	r.seedEmbText(t, "alpha")
	r.startRunBySQL(t, embSource, 0)
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		ChatRoute: "chat", TaskWorkers: 1,
	}
	withWorker(t, r.owner, &cfg)
	brain, err := New(t.Context(), cfg, servingPools(t, r.owner), WithLogger(slog.New(slog.NewTextHandler(r.log, nil))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(brain.Close)
	if jobs := r.enriched(t, embSource, ""); len(jobs) != 1 || jobs[0].Attempt != 1 {
		t.Errorf("jobs = %+v, want one at attempt 1", jobs)
	}
	r.endings(t, "gateway")
}

// UPM-330 4.f.
func TestEnrichChecksBeforeTheSecondAsk(t *testing.T) {
	r := newEmbRig(t)
	r.distillRoute(t, embManager, "everyone", "chat")
	r.chat.answer = func(int) (string, domain.FailureClass) {
		r.during(t, dropShare, embMember)
		return "{", domain.ClassOK
	}
	embeds := r.countPrefixEmbeds()
	id := r.addText(t, r.member, r.shareTea(t), "Ada prefers oolong tea.")
	r.enriched(t, id, "")
	if chats := r.chatCalls(); !slices.Equal(chats, []int{1}) || embeds() != 0 {
		t.Errorf("chats = %v, embeds = %d, want one and none", chats, embeds())
	}
	r.endings(t)
}

// UPM-330 4.g.
func TestEnrichChecksBeforeTheNextSlice(t *testing.T) {
	r := newEmbRig(t)
	r.distillRoute(t, embManager, "everyone", "chat")
	r.chat.answer = func(n int) (string, domain.FailureClass) {
		if n == 2 {
			r.during(t, disablePerson, embMember)
		}
		return "{", domain.ClassOK
	}
	embeds := r.countPrefixEmbeds()
	id := r.addText(t, r.member, r.shareTea(t), enrichBody(2))
	if jobs := r.enriched(t, id, "", ""); len(jobs) != 1 {
		t.Errorf("jobs = %+v, want no second one", jobs)
	}
	if chats := r.chatCalls(); !slices.Equal(chats, []int{2}) || embeds() != 0 {
		t.Errorf("chats = %v, embeds = %d, want two and none", chats, embeds())
	}
	r.endings(t, "access")
}

// UPM-330 8.b and 13.b.
func TestEnrichDoesNotAskABadChunkAgain(t *testing.T) {
	r := newEmbRig(t)
	r.distillRoute(t, embManager, "everyone", "chat")
	r.chat.answer = func(n int) (string, domain.FailureClass) {
		switch n {
		case 1, 2, 5: // chunk 0 twice, chunk 2 once
			return "{", domain.ClassOK
		case 3: // chunk 1 once
			return "", domain.ClassTransient
		}
		return enrichAnswer, domain.ClassOK
	}
	id := r.addText(t, r.member, r.addFolder(t, r.member), enrichBody(3))
	jobs := r.enriched(t, id, "", enrichPrefix, enrichPrefix)
	if len(jobs) != 2 || jobs[0].FromSeq != 0 || jobs[1].FromSeq != 1 || jobs[0].Run != jobs[1].Run || jobs[0].Run == "" {
		t.Errorf("jobs = %+v, want two of one run, from 0 and from 1", jobs)
	}
	if chats := r.chatCalls(); !slices.Equal(chats, []int{2, 2, 2}) {
		t.Errorf("chats = %v, want two for each chunk", chats)
	}
	r.endings(t)
}

// UPM-330 10.b.
func TestEnrichWithoutAnEmbeddingModel(t *testing.T) {
	r := newEmbRig(t)
	pgtest.SetEmbeddingModel(t, r.owner, "", "")
	r.distillRoute(t, embManager, "everyone", "chat")
	r.chat.answer = always(enrichAnswer)
	const body = "Ada prefers oolong tea."
	id := r.addText(t, r.member, r.addFolder(t, r.member), body)
	r.enriched(t, id, enrichPrefix)
	if got, want := r.chunks(t, id), (enrichedChunk{Prefix: enrichPrefix, Body: body}); !slices.Equal(got, []enrichedChunk{want}) {
		t.Errorf("chunks = %+v, want %+v", got, want)
	}
	r.endings(t)
}

// UPM-330 6.d.
func TestEnrichOldJobLeavesTheNewRun(t *testing.T) {
	replaceDuringChat(t, true)
}

// UPM-330 16.e.
func TestNewContentEndsTheOldRun(t *testing.T) {
	replaceDuringChat(t, false)
}

// Hold the replacement's answer until the job for the old run has ended.
func replaceDuringChat(t *testing.T, recreate bool) {
	t.Helper()
	r := newEmbRig(t)
	r.distillRoute(t, embManager, "everyone", "chat")
	embeds := r.countPrefixEmbeds()
	hit := make(chan int, 2)
	first, second := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(first) })
	finish := sync.OnceFunc(func() { close(second) })
	defer release()
	defer finish()
	r.chat.answer = func(n int) (string, domain.FailureClass) {
		switch n {
		case 1:
			hit <- n
			<-first
		case 2:
			hit <- n
			<-second
		}
		return enrichAnswer, domain.ClassOK
	}
	wait := func(want int) {
		t.Helper()
		select {
		case n := <-hit:
			if n != want {
				t.Fatalf("chat %d, want %d", n, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("chat %d did not start", want)
		}
	}
	folder := r.shareTea(t)
	const body = "Ada prefers oolong tea."
	id := r.addText(t, r.member, folder, body)
	wait(1)
	old := r.source(t, id)
	path := "/api/knowledge/folders/" + folder + "/sources"
	who, user, text, revision := r.member, embMember, "Ada prefers green tea.", 2
	if recreate {
		who, user, text, revision = r.manager, embManager, body, 1
		req := httptest.NewRequest(http.MethodDelete, path+"/"+id, nil)
		req.AddCookie(who)
		rec := httptest.NewRecorder()
		r.brain.Handler().ServeHTTP(rec, req)
		if rec.Code != 204 {
			t.Fatalf("delete = %d %s, want 204", rec.Code, rec.Body)
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"source_id":"`+id+`","title":"Guide","body":"`+text+`"}`))
	req.AddCookie(who)
	rec := httptest.NewRecorder()
	r.brain.Handler().ServeHTTP(rec, req)
	want := fmt.Sprintf(`{"chunks":1,"id":"%s","revision":%d,"skipped":false}`+"\n", id, revision)
	if rec.Code != 201 || rec.Body.String() != want {
		t.Fatalf("POST = %d %s, want 201 %s", rec.Code, rec.Body, want)
	}
	wait(2)
	next := r.source(t, id)
	if next.Status != "indexing" || next.Run == "" || next.Run == old.Run || next.Body != text || next.Revision != revision {
		t.Fatalf("new source %+v, want a new run over revision %d after %+v", next, revision, old)
	}
	release()
	deadline := time.Now().Add(10 * time.Second)
	for {
		jobs := r.enrichJobs(t)
		if len(jobs) == 2 && jobs[0].State == "completed" {
			want := []enrichRow{{embMember, id, old.Run, 0, 1, "completed"}, {user, id, next.Run, 0, 1, "running"}}
			if !slices.Equal(jobs, want) {
				t.Fatalf("jobs %+v, want %+v", jobs, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("old job did not finish: %+v", jobs)
		}
	}
	if got, chunks := r.source(t, id), r.chunks(t, id); got != next || len(chunks) != 1 || chunks[0].Prefix != "" || embeds() != 0 {
		t.Fatalf("source %+v, chunks %+v, embeds %d, want the new run untouched", got, chunks, embeds())
	}
	finish()
	r.enriched(t, id, enrichPrefix)
	if embeds() != 1 {
		t.Errorf("prefix embeds = %d, want 1", embeds())
	}
	if recreate {
		var member, manager, total int
		err := r.owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE user_id = $1::uuid),
			count(*) FILTER (WHERE user_id = $2::uuid), count(*) FROM gateway.ledger WHERE route = 'knowledge-distill'`,
			embMember, embManager).Scan(&member, &manager, &total)
		if err != nil || member != 1 || manager != 1 || total != 2 {
			t.Errorf("chat ledger member %d manager %d total %d, %v, want one each", member, manager, total, err)
		}
	}
	r.endings(t)
}

// UPM-330 8.a.
func TestEnrichRetryDoesNotPayTwice(t *testing.T) {
	r := newEmbRig(t)
	r.distillRoute(t, embManager, "everyone", "chat")
	r.chat.answer = func(n int) (string, domain.FailureClass) {
		if n == 2 {
			return "", domain.ClassTransient
		}
		return enrichAnswer, domain.ClassOK
	}
	id := r.addText(t, r.member, r.addFolder(t, r.member), enrichBody(3))
	jobs := r.enriched(t, id, enrichPrefix, enrichPrefix, enrichPrefix)
	if got := r.chatCalls(); !slices.Equal(got, []int{1, 2, 1}) || len(jobs) != 1 || jobs[0].Attempt != 2 {
		t.Errorf("chats %v jobs %+v, want 1, 2, 1 over two attempts", got, jobs)
	}
}

// UPM-330 10.g and 10.h.
func TestEnrichCrossesAReindex(t *testing.T) {
	const body = "Ada prefers oolong tea."
	const input = enrichPrefix + "\n" + body
	for _, start := range []string{"old", "no model"} {
		t.Run(start, func(t *testing.T) {
			var requests, calls atomic.Int32
			r := newEmbRigWithEmbedHook(t, func(r *embRig, inputs []string, status int) {
				if !slices.Equal(inputs, []string{input}) {
					return
				}
				n := requests.Add(1)
				if n == 1 && start == "no model" {
					if status != 409 {
						t.Errorf("first embed status = %d, want 409", status)
					}
					r.during(t, `UPDATE identity.workspace SET embed_account_id = $1::uuid, embed_model = 'next' WHERE id`, embNext)
					r.during(t, `UPDATE knowledge.chunks SET embedding = $1::halfvec(1024), embedding_model = 'next' WHERE body = $2`,
						"[1"+strings.Repeat(",0", 1023)+"]", body)
				} else if status != 200 {
					t.Errorf("embed %d status = %d, want 200", n, status)
				}
			})
			wantCalls := int32(2)
			if start == "no model" {
				pgtest.SetEmbeddingModel(t, r.owner, "", "")
				wantCalls = 1
			}
			r.provider.axis = func(model, text string) int {
				if text != input {
					return 0
				}
				calls.Add(1)
				if model == "old" {
					r.during(t, `UPDATE identity.workspace SET embed_account_id = $1::uuid, embed_model = 'next' WHERE id`, embNext)
					return 1
				}
				return 2
			}
			r.distillRoute(t, embManager, "everyone", "chat")
			r.chat.answer = always(enrichAnswer)
			id := r.addText(t, r.member, r.addFolder(t, r.member), body)
			r.enriched(t, id, enrichPrefix)
			if chats := r.chatCalls(); !slices.Equal(chats, []int{1}) || requests.Load() != 2 || calls.Load() != wantCalls {
				t.Errorf("chats %v, embed requests %d, provider calls %d, want 1, 2, %d", chats, requests.Load(), calls.Load(), wantCalls)
			}
			want := enrichedChunk{Body: body, Prefix: enrichPrefix, Model: "next", Vector: "[0,0,1" + strings.Repeat(",0", 1021) + "]"}
			if got := r.chunks(t, id); !slices.Equal(got, []enrichedChunk{want}) {
				t.Errorf("chunks %+v, want the next model's vector of prefix and body", got)
			}
		})
	}
}

// UPM-330 12.d.
func TestPrefixIsNeverShown(t *testing.T) {
	for _, model := range []string{"none", "old"} {
		t.Run(model, func(t *testing.T) {
			r := newEmbRig(t)
			if model == "none" {
				pgtest.SetEmbeddingModel(t, r.owner, "", "")
			}
			r.distillRoute(t, embManager, "everyone", "chat")
			r.chat.answer = always(`{"context":"zebra","statements":[]}`)
			folder := r.addFolder(t, r.member)
			id := r.addText(t, r.member, folder, "Ada prefers oolong tea.")
			r.enriched(t, id, "zebra")
			base := "/api/knowledge/folders/" + folder
			for _, path := range []string{base + "/search?q=zebra", "/api/knowledge/search?q=zebra", base + "/sources", base + "/sources/" + id} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.AddCookie(r.member)
				rec := httptest.NewRecorder()
				r.brain.Handler().ServeHTTP(rec, req)
				body := rec.Body.String()
				if rec.Code != 200 || strings.Contains(body, "zebra") {
					t.Errorf("GET %s = %d %s, want 200 without prefix", path, rec.Code, body)
				}
				if model == "none" && strings.Contains(path, "/search") {
					if body != "[]\n" && body != `{"hits":[],"message":"No passage in knowledge answers this","unranked":true}`+"\n" {
						t.Errorf("GET %s = %s, want no hits", path, body)
					}
				} else if !strings.Contains(body, id) {
					t.Errorf("GET %s = %s, want source %s", path, body, id)
				}
			}
		})
	}
}
