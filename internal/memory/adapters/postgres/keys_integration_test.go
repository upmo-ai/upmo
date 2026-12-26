//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/memory/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/memory/app"
	"github.com/upmo-ai/upmo/internal/memory/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	adaID  = person
	bobID  = "018f3b2c-7a10-7c4a-8e11-222222222222"
	ranaID = "018f3b2c-7a10-7c4a-8e11-666666666666"
)

func TestNewValueReplacesOld(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	first := canned(40, "I live in Oslo")
	first.At = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	second := canned(41, "I moved to Berlin")
	second.At = first.At.Add(time.Hour)
	if _, err := app.Extract(ctx, store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, first); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Extract(ctx, store, proposal("Lives in Berlin", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, second); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, owner, adaID, "Lives in Berlin", 1)
	assertCurrent(t, owner, adaID, "", 1)
	var invalidAt time.Time
	var successor string
	if err := owner.QueryRow(ctx, `
		SELECT old.invalid_at, old.superseded_by::text
		FROM memory.facts AS old
		JOIN memory.facts AS next ON next.id = old.superseded_by
		WHERE old.user_id = $1 AND old.claim = 'Lives in Oslo' AND next.claim = 'Lives in Berlin'`, adaID).Scan(&invalidAt, &successor); err != nil {
		t.Fatal(err)
	}
	if !invalidAt.Equal(second.At) || successor == "" {
		t.Fatalf("Oslo invalid_at=%s successor=%q, want %s and Berlin", invalidAt, successor, second.At)
	}

	t.Run("newer message wins", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		store := postgres.Facts{Pool: pgtest.App(t, owner)}
		old := canned(42, "I live in Berlin")
		old.At = time.Date(2025, 7, 1, 10, 0, 0, 0, time.UTC)
		newer := canned(43, "I live in Amsterdam")
		newer.At = time.Date(2025, 12, 25, 10, 0, 0, 0, time.UTC)
		for _, item := range []struct {
			src app.Source
			p   *scriptPropose
		}{{old, proposal("Lives in Berlin", "me", "I", "home city", false)}, {newer, proposal("Lives in Amsterdam", "me", "I", "home city", false)}} {
			if _, err := app.Extract(context.Background(), store, item.p, &scriptEmbed{model: "model-a"}, item.src); err != nil {
				t.Fatal(err)
			}
		}
		assertCurrent(t, owner, adaID, "Lives in Amsterdam", 1)
		assertCurrent(t, owner, adaID, "", 1)
	})

	t.Run("same claim confirms", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		store := postgres.Facts{Pool: pgtest.App(t, owner)}
		src := canned(44, "I live in Oslo")
		for seq := 44; seq <= 45; seq++ {
			src.Seq = seq
			if _, err := app.Extract(context.Background(), store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, src); err != nil {
				t.Fatal(err)
			}
		}
		assertCurrent(t, owner, adaID, "Lives in Oslo", 1)
		assertCurrent(t, owner, adaID, "", 1)
	})

	t.Run("later item wins", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		store := postgres.Facts{Pool: pgtest.App(t, owner)}
		src := canned(46, "I live in Oslo and Berlin")
		prop := &scriptPropose{bodies: []string{`[{"claim":"Lives in Oslo","changes_behavior":true,"subject":"me","mention":"I","attribute":"home city","many":false},{"claim":"Lives in Berlin","changes_behavior":true,"subject":"me","mention":"I","attribute":"home city","many":false}]`}}
		if _, err := app.Extract(context.Background(), store, prop, &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(0), axisVec(1)}}, src); err != nil {
			t.Fatal(err)
		}
		assertCurrent(t, owner, adaID, "Lives in Berlin", 1)
		assertCurrent(t, owner, adaID, "", 1)
	})
}

func TestOneCurrentValuePerKey(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	subject := insertSubject(t, owner, adaID, "Ada", adaID)
	_, err := owner.Exec(context.Background(), keyedFactSQL,
		adaID, subject, "home city", false, "Lives in Oslo", hashBytes("Lives in Oslo"), time.Now().UTC(), axis(0), "model-a", sourceID, 100)
	if err != nil {
		t.Fatal(err)
	}
	_, err = owner.Exec(context.Background(), keyedFactSQL,
		adaID, subject, "home city", false, "Lives in Berlin", hashBytes("Lives in Berlin"), time.Now().UTC(), axis(1), "model-a", sourceID, 101)
	assertCode(t, err, "23505")
}

func TestManyValuesStay(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	for _, item := range []struct {
		seq, vector int
		claim, text string
	}{
		{50, 0, "Speaks Norwegian", "I speak Norwegian"},
		{51, 1, "Speaks Swedish", "I speak Swedish"},
	} {
		if _, err := app.Extract(context.Background(), store, proposal(item.claim, "me", "I", "languages spoken", true), &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(item.vector)}}, canned(item.seq, item.text)); err != nil {
			t.Fatal(err)
		}
	}
	assertCurrent(t, owner, adaID, "", 2)

	t.Run("close values are kept", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		store := postgres.Facts{Pool: pgtest.App(t, owner)}
		for _, item := range []struct {
			claim  string
			vector []float32
		}{
			{"Speaks Norwegian", axisVec(0)},
			{"Speaks Swedish", cosineVec(0.96)},
		} {
			if _, err := app.Extract(context.Background(), store, proposal(item.claim, "me", "I", "languages spoken", true), &scriptEmbed{model: "model-a", vecs: [][]float32{item.vector}}, canned(52+len(item.claim), "I "+strings.ToLower(item.claim))); err != nil {
				t.Fatal(err)
			}
		}
		assertCurrent(t, owner, adaID, "", 2)
	})
}

func TestKeyKeepsItsFlag(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		firstMany, secondMany bool
		want                  string
	}{
		{"many stays many", true, false, "Speaks Swedish"},
		{"single stays single", false, true, "Lives in Berlin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := up(t)
			seedUser(t, owner, adaID, "Ada")
			store := postgres.Facts{Pool: pgtest.App(t, owner)}
			attribute := "languages spoken"
			first, second := "Speaks Norwegian", "Speaks Swedish"
			if !tc.firstMany {
				attribute, first, second = "home city", "Lives in Oslo", "Lives in Berlin"
			}
			for _, item := range []struct {
				claim string
				many  bool
				seq   int
			}{
				{first, tc.firstMany, 60},
				{second, tc.secondMany, 61},
			} {
				if _, err := app.Extract(context.Background(), store, proposal(item.claim, "me", "I", attribute, item.many), &scriptEmbed{model: "model-a"}, canned(item.seq, "I "+strings.ToLower(item.claim))); err != nil {
					t.Fatal(err)
				}
			}
			var rows int
			if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM memory.facts WHERE user_id = $1 AND invalid_at IS NULL AND many = $2`, adaID, tc.firstMany).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			wantRows := 1
			if tc.firstMany {
				wantRows = 2
			}
			if rows != wantRows {
				t.Fatalf("active rows with many=%t: %d, want %d", tc.firstMany, rows, wantRows)
			}
			assertCurrent(t, owner, adaID, tc.want, 1)
			assertCurrent(t, owner, adaID, "", wantRows)
		})
	}
}

func TestCloseValueStillReplaces(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	for _, item := range []struct {
		claim, text string
		seq         int
		vector      []float32
	}{
		{"Lives in Oslo", "I live in Oslo", 70, axisVec(0)},
		{"Lives in Bergen", "I live in Bergen", 71, cosineVec(0.97)},
	} {
		if _, err := app.Extract(context.Background(), store, proposal(item.claim, "me", "I", "home city", false), &scriptEmbed{model: "model-a", vecs: [][]float32{item.vector}}, canned(item.seq, item.text)); err != nil {
			t.Fatal(err)
		}
	}
	assertCurrent(t, owner, adaID, "Lives in Bergen", 1)
	assertCurrent(t, owner, adaID, "", 1)

	t.Run("typed value does not block replacement", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		subject := insertSubject(t, owner, adaID, "Ada", adaID)
		ctx := context.Background()
		at := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
		var typedOsloID, berlinID string
		if err := owner.QueryRow(ctx, `INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, last_confirmed_at, embedding, embedding_model, source_kind, source_id, source_seq, created_at) VALUES ($1, 'user', 'Lives in Oslo', $2, $3, $3, $4::halfvec(1024), 'model-a', 'person', $5, 0, $3) RETURNING id::text`, adaID, hashBytes("Lives in Oslo"), at, axis(0), sourceID).Scan(&typedOsloID); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, keyedFactSQL+` RETURNING id::text`, adaID, subject, "home city", false, "Lives in Berlin", hashBytes("Lives in Berlin"), at.Add(time.Hour), axis(1), "model-a", sourceID, 72).Scan(&berlinID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.Extract(ctx, postgres.Facts{Pool: pgtest.App(t, owner)}, proposal("Lives in Bergen", "me", "I", "home city", false), &scriptEmbed{model: "model-a", vecs: [][]float32{cosineVec(0.97)}}, canned(73, "I live in Bergen")); err != nil {
			t.Fatal(err)
		}
		assertCurrent(t, owner, adaID, "Lives in Bergen", 1)
		assertCurrent(t, owner, adaID, "Lives in Oslo", 1)
		assertCurrent(t, owner, adaID, "", 2)
		var typedOsloActive bool
		var bergenID string
		if err := owner.QueryRow(ctx, `SELECT invalid_at IS NULL FROM memory.facts WHERE id = $1::uuid`, typedOsloID).Scan(&typedOsloActive); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT id::text FROM memory.facts WHERE user_id = $1 AND claim = 'Lives in Bergen' AND invalid_at IS NULL`, adaID).Scan(&bergenID); err != nil {
			t.Fatal(err)
		}
		var berlinSuccessor string
		if err := owner.QueryRow(ctx, `SELECT superseded_by::text FROM memory.facts WHERE id = $1::uuid`, berlinID).Scan(&berlinSuccessor); err != nil {
			t.Fatal(err)
		}
		if !typedOsloActive || berlinSuccessor != bergenID {
			t.Fatalf("typed Oslo active=%t Berlin successor=%q, want true and %q", typedOsloActive, berlinSuccessor, bergenID)
		}
	})
}

func TestFactKeyIsWhole(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	subject := insertSubject(t, owner, adaID, "Ada", adaID)
	for _, tc := range []struct {
		subject   any
		attribute any
	}{
		{subject, ""},
		{nil, "x"},
	} {
		_, err := owner.Exec(context.Background(), `INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, last_confirmed_at, source_kind, source_id, source_seq, created_at, subject_id, attribute, many) VALUES ($1, 'tool', 'x', $2, now(), now(), 'chat', $3, 1, now(), $4, $5, false)`, adaID, hashBytes("x"), sourceID, tc.subject, tc.attribute)
		assertCode(t, err, "23514")
	}
}

func TestSubjectOfAnotherPerson(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	seedUser(t, owner, bobID, "Bob")
	subject := insertSubject(t, owner, adaID, "Ada", adaID)
	tx := appTx(t, owner, bobID)
	_, err := tx.Exec(context.Background(), `INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, last_confirmed_at, source_kind, source_id, source_seq, created_at, subject_id, attribute, many) VALUES ($1, 'tool', 'Bob lives in Oslo', $2, now(), now(), 'chat', $3, 1, now(), $4, 'home city', false)`, bobID, hashBytes("Bob lives in Oslo"), sourceID, subject)
	assertCode(t, err, "23503")
}

func TestSubjectAccessIsOwn(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	seedUser(t, owner, bobID, "Bob")
	subject := insertSubject(t, owner, adaID, "Ada", adaID)
	tx := appTx(t, owner, bobID)
	var rows int
	if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM memory.subjects WHERE id = $1`, subject).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("select rows=%d, want 0", rows)
	}
	tag, err := tx.Exec(context.Background(), `UPDATE memory.subjects SET name = 'stolen' WHERE id = $1`, subject)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("update rows=%d, want 0", tag.RowsAffected())
	}
	_, err = tx.Exec(context.Background(), `DELETE FROM memory.subjects WHERE id = $1`, subject)
	assertCode(t, err, "42501")
}

func TestMemberIsOneSubject(t *testing.T) {
	for _, tc := range []struct {
		name       string
		items      []struct{ text, claim, subject, mention, attribute string }
		wantActive int
	}{
		{"me", []struct{ text, claim, subject, mention, attribute string }{{"I live in Oslo", "Lives in Oslo", "me", "I", "home city"}, {"Ada moved to Berlin", "Lives in Berlin", "Ada", "Ada", "home city"}}, 1},
		{"member prefix", []struct{ text, claim, subject, mention, attribute string }{{"Rana likes tea", "Rana likes tea", "Rana", "Rana", "likes"}, {"@rana works in Oslo", "Rana works in Oslo", "@rana", "@rana", "work city"}}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := up(t)
			seedUser(t, owner, adaID, "Ada")
			seedUser(t, owner, ranaID, "Rana Ahmed")
			store := postgres.Facts{Pool: pgtest.App(t, owner)}
			for i, item := range tc.items {
				if _, err := app.Extract(context.Background(), store, proposal(item.claim, item.subject, item.mention, item.attribute, false), &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(i)}}, canned(80+i, item.text)); err != nil {
					t.Fatal(err)
				}
			}
			var subjects, active int
			if err := owner.QueryRow(context.Background(), `SELECT count(DISTINCT subject_id), count(*) FILTER (WHERE invalid_at IS NULL) FROM memory.facts WHERE user_id = $1`, adaID).Scan(&subjects, &active); err != nil {
				t.Fatal(err)
			}
			if subjects != 1 || active != tc.wantActive {
				t.Fatalf("subjects=%d active=%d, want 1 %d", subjects, active, tc.wantActive)
			}
			{
				var identityID string
				if err := owner.QueryRow(context.Background(), `SELECT identity_id::text FROM memory.subjects WHERE user_id = $1`, adaID).Scan(&identityID); err != nil {
					t.Fatal(err)
				}
				wantIdentity := adaID
				if tc.name == "member prefix" {
					wantIdentity = ranaID
				}
				if identityID != wantIdentity {
					t.Fatalf("identity_id=%q, want %q", identityID, wantIdentity)
				}
			}
		})
	}
}

func TestOwnFirstName(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada Lovelace")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	if _, err := app.Extract(context.Background(), store, proposal("Ada lives in Oslo", "Ada", "Ada", "home city", false), &scriptEmbed{model: "model-a"}, canned(81, "Ada lives in Oslo")); err != nil {
		t.Fatal(err)
	}
	seedUser(t, owner, bobID, "Ada Byron")
	if _, err := app.Extract(context.Background(), store, proposal("Ada works in Berlin", "Ada", "Ada", "work city", false), &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(1)}}, canned(82, "Ada works in Berlin")); err != nil {
		t.Fatal(err)
	}
	var own, unlinked int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE identity_id = $2::uuid), count(*) FILTER (WHERE identity_id IS NULL) FROM memory.subjects WHERE user_id = $1`, adaID, adaID).Scan(&own, &unlinked); err != nil {
		t.Fatal(err)
	}
	if own != 1 || unlinked != 1 {
		t.Fatalf("own=%d unlinked=%d, want 1 1", own, unlinked)
	}
}

func TestResolveUsesEverySubject(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	for i := 0; i < 35; i++ {
		insertSubject(t, owner, adaID, fmt.Sprintf("Subject %d", i), "")
	}
	var last string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM memory.subjects WHERE user_id = $1 ORDER BY id OFFSET 34 LIMIT 1`, adaID).Scan(&last); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE memory.subjects SET aliases = ARRAY['Last Alias'] WHERE user_id = $1 AND id = $2::uuid`, adaID, last); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Extract(context.Background(), postgres.Facts{Pool: pgtest.App(t, owner)}, proposal("Last Alias lives in Oslo", "Last Alias", "Last Alias", "home city", false), &scriptEmbed{model: "model-a"}, canned(83, "Last Alias lives in Oslo")); err != nil {
		t.Fatal(err)
	}
	var subjects int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM memory.subjects WHERE user_id = $1`, adaID).Scan(&subjects); err != nil {
		t.Fatal(err)
	}
	if subjects != 35 {
		t.Fatalf("subjects=%d, want 35", subjects)
	}
}

func TestActiveBeatsForgotten(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	src := canned(84, "I live in Oslo")
	if _, err := app.Extract(context.Background(), store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, src); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM memory.facts WHERE user_id = $1 AND invalid_at IS NULL`, adaID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := app.Forget(context.Background(), store, adaID, id, src.At.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := app.AddFact(context.Background(), store, adaID, "Lives in Oslo", src.At.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	src.Seq++
	src.At = src.At.Add(3 * time.Hour)
	rep, err := app.Extract(context.Background(), store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, src)
	if err != nil {
		t.Fatal(err)
	}
	var confirmed time.Time
	if err := owner.QueryRow(context.Background(), `SELECT last_confirmed_at FROM memory.facts WHERE user_id = $1 AND invalid_at IS NULL AND claim = 'Lives in Oslo'`, adaID).Scan(&confirmed); err != nil {
		t.Fatal(err)
	}
	if rep.Reinforced != 1 || !confirmed.Equal(src.At) {
		t.Fatalf("report=%+v confirmed=%s, want one confirmation at %s", rep, confirmed, src.At)
	}
}

func TestBatchIsJudgedInOrder(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	if _, err := app.Extract(context.Background(), store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, canned(85, "I live in Oslo")); err != nil {
		t.Fatal(err)
	}
	prop := &scriptPropose{bodies: []string{`[{"claim":"Lives in Berlin","changes_behavior":true,"subject":"me","mention":"I","attribute":"home city","many":false},{"claim":"Lives in Oslo","changes_behavior":true,"subject":"me","mention":"I","attribute":"home city","many":false}]`}}
	if _, err := app.Extract(context.Background(), store, prop, &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(0), axisVec(1)}}, canned(86, "I live in Berlin and Oslo")); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, owner, adaID, "Lives in Oslo", 1)
	assertCurrent(t, owner, adaID, "Lives in Berlin", 0)
}

func TestLateMessageDoesNotReplace(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	berlin := canned(90, "I moved to Berlin")
	berlin.At = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	oslo := canned(91, "I live in Oslo")
	oslo.At = berlin.At.Add(-time.Hour)
	for _, item := range []struct {
		src   app.Source
		claim string
	}{{berlin, "Lives in Berlin"}, {oslo, "Lives in Oslo"}} {
		if _, err := app.Extract(context.Background(), store, proposal(item.claim, "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, item.src); err != nil {
			t.Fatal(err)
		}
	}
	assertCurrent(t, owner, adaID, "Lives in Berlin", 1)
	assertCurrent(t, owner, adaID, "", 1)
	var invalidAt time.Time
	var osloSuccessor, berlinID string
	if err := owner.QueryRow(context.Background(), `SELECT invalid_at, superseded_by::text FROM memory.facts WHERE user_id = $1 AND claim = 'Lives in Oslo'`, adaID).Scan(&invalidAt, &osloSuccessor); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM memory.facts WHERE user_id = $1 AND claim = 'Lives in Berlin'`, adaID).Scan(&berlinID); err != nil {
		t.Fatal(err)
	}
	if !invalidAt.Equal(berlin.At) || osloSuccessor != berlinID {
		t.Fatalf("late invalid_at=%s successor=%q, want %s and %q", invalidAt, osloSuccessor, berlin.At, berlinID)
	}
}

func TestEditKeepsTheKey(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	subject := insertSubject(t, owner, adaID, "Ada", adaID)
	ctx := context.Background()
	var old string
	at := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
	if err := owner.QueryRow(ctx, keyedFactSQL+` RETURNING id::text`, adaID, subject, "home city", false, "Lives in Oslo", hashBytes("Lives in Oslo"), at, axis(0), "model-a", sourceID, 92).Scan(&old); err != nil {
		t.Fatal(err)
	}
	next, err := app.EditFact(ctx, postgres.Facts{Pool: pgtest.App(t, owner)}, adaID, old, "Lives in Berlin", at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, owner, adaID, "Lives in Berlin", 1)
	assertCurrent(t, owner, adaID, "", 1)
	var nextSubject, attribute string
	var many bool
	var oldSuccessor string
	if err := owner.QueryRow(ctx, `SELECT subject_id::text, attribute, many FROM memory.facts WHERE id = $1::uuid`, next).Scan(&nextSubject, &attribute, &many); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT superseded_by::text FROM memory.facts WHERE id = $1::uuid`, old).Scan(&oldSuccessor); err != nil {
		t.Fatal(err)
	}
	if nextSubject != subject || attribute != "home city" || many || oldSuccessor != next {
		t.Fatalf("next=(subject=%q attribute=%q many=%t) old successor=%q", nextSubject, attribute, many, oldSuccessor)
	}
	if _, err := app.AddFact(ctx, postgres.Facts{Pool: pgtest.App(t, owner)}, adaID, "Lives in Dhaka", at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := app.EditFact(ctx, postgres.Facts{Pool: pgtest.App(t, owner)}, adaID, next, "Lives in Dhaka", at.Add(3*time.Hour)); !errors.Is(err, app.ErrDuplicate) {
		t.Fatalf("duplicate edit: %v", err)
	}
	var activeClaim, activeSubject, activeAttribute string
	var activeMany bool
	if err := owner.QueryRow(ctx, `SELECT claim, subject_id::text, attribute, many FROM memory.facts WHERE id = $1::uuid AND invalid_at IS NULL`, next).Scan(&activeClaim, &activeSubject, &activeAttribute, &activeMany); err != nil {
		t.Fatal(err)
	}
	if activeClaim != "Lives in Berlin" || activeSubject != subject || activeAttribute != "home city" || activeMany {
		t.Fatalf("active keyed row=(claim=%q subject=%q attribute=%q many=%t)", activeClaim, activeSubject, activeAttribute, activeMany)
	}
}

func TestSameWordsOtherKey(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	subject := insertSubject(t, owner, adaID, "Ada", adaID)
	ctx := context.Background()
	at := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
	var osloID, typedBerlinID string
	if err := owner.QueryRow(ctx, keyedFactSQL+` RETURNING id::text`, adaID, subject, "home city", false, "Lives in Oslo", hashBytes("Lives in Oslo"), at, axis(0), "model-a", sourceID, 93).Scan(&osloID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, last_confirmed_at, source_kind, source_id, source_seq, created_at) VALUES ($1, 'user', 'Lives in Berlin', $2, $3, $3, 'person', $4, 0, $3) RETURNING id::text`, adaID, hashBytes("Lives in Berlin"), at.Add(time.Hour), sourceID).Scan(&typedBerlinID); err != nil {
		t.Fatal(err)
	}
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	if _, err := app.Extract(ctx, store, proposal("Lives in Berlin", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, canned(94, "I live in Berlin")); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, owner, adaID, "Lives in Berlin", 1)
	assertCurrent(t, owner, adaID, "", 1)
	var berlinID, trust, attribute string
	var berlinSubject string
	if err := owner.QueryRow(ctx, `SELECT id::text, trust, subject_id::text, attribute FROM memory.facts WHERE user_id = $1 AND claim = 'Lives in Berlin' AND invalid_at IS NULL`, adaID).Scan(&berlinID, &trust, &berlinSubject, &attribute); err != nil {
		t.Fatal(err)
	}
	if trust != "user" || berlinSubject != subject || attribute != "home city" {
		t.Fatalf("Berlin=(trust=%q subject=%q attribute=%q)", trust, berlinSubject, attribute)
	}
	for _, id := range []string{osloID, typedBerlinID} {
		var successor string
		if err := owner.QueryRow(ctx, `SELECT superseded_by::text FROM memory.facts WHERE id = $1::uuid`, id).Scan(&successor); err != nil {
			t.Fatal(err)
		}
		if successor != berlinID {
			t.Fatalf("old row %s successor=%q, want %q", id, successor, berlinID)
		}
	}

	t.Run("other keyed fact is confirmed", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		subject := insertSubject(t, owner, adaID, "Ada", adaID)
		ctx := context.Background()
		at := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
		for _, item := range []struct {
			attribute, claim string
			seq              int
		}{
			{"home city", "Lives in Oslo", 95},
			{"work city", "Lives in Berlin", 96},
		} {
			if _, err := owner.Exec(ctx, keyedFactSQL, adaID, subject, item.attribute, false, item.claim, hashBytes(item.claim), at.Add(time.Duration(item.seq-95)*time.Minute), axis(item.seq), "model-a", sourceID, item.seq); err != nil {
				t.Fatal(err)
			}
		}
		rep, err := app.Extract(ctx, postgres.Facts{Pool: pgtest.App(t, owner)}, proposal("Lives in Berlin", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, canned(97, "I live in Berlin"))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Reinforced != 1 || rep.Inserted != 0 {
			t.Fatalf("report=%+v, want one confirmation", rep)
		}
		assertCurrent(t, owner, adaID, "", 2)
		var homeConfirmed, workConfirmed time.Time
		if err := owner.QueryRow(ctx, `SELECT last_confirmed_at FROM memory.facts WHERE user_id = $1 AND attribute = 'home city'`, adaID).Scan(&homeConfirmed); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT last_confirmed_at FROM memory.facts WHERE user_id = $1 AND attribute = 'work city'`, adaID).Scan(&workConfirmed); err != nil {
			t.Fatal(err)
		}
		if !homeConfirmed.Equal(at) || !workConfirmed.Equal(canned(97, "I live in Berlin").At) {
			t.Fatalf("home=%s work=%s", homeConfirmed, workConfirmed)
		}
	})
}

func TestReplacedValueCanReturn(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	var firstOslo string
	for i, item := range []struct {
		claim string
		text  string
	}{
		{"Lives in Oslo", "I live in Oslo"},
		{"Lives in Berlin", "I moved to Berlin"},
		{"Lives in Oslo", "I moved back to Oslo"},
	} {
		if _, err := app.Extract(context.Background(), store, proposal(item.claim, "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, canned(100+i, item.text)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := owner.QueryRow(context.Background(), `SELECT id::text FROM memory.facts WHERE user_id = $1 AND claim = 'Lives in Oslo'`, adaID).Scan(&firstOslo); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertCurrent(t, owner, adaID, "Lives in Oslo", 1)
	assertCurrent(t, owner, adaID, "", 1)
	var rows int
	var activeOslo string
	if err := owner.QueryRow(context.Background(), `SELECT count(*), max(id::text) FILTER (WHERE invalid_at IS NULL AND claim = 'Lives in Oslo') FROM memory.facts WHERE user_id = $1`, adaID).Scan(&rows, &activeOslo); err != nil {
		t.Fatal(err)
	}
	if rows != 3 || activeOslo == firstOslo {
		t.Fatalf("rows=%d active Oslo=%q first Oslo=%q", rows, activeOslo, firstOslo)
	}
}

func TestForgottenStaysForgotten(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	src := canned(110, "I live in Oslo")
	if _, err := app.Extract(context.Background(), store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, src); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM memory.facts WHERE user_id = $1`, adaID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := app.Forget(context.Background(), store, adaID, id, src.At.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	src.Seq++
	if _, err := app.Extract(context.Background(), store, proposal("Lives in Oslo", "me", "I", "home city", false), &scriptEmbed{model: "model-a"}, src); err != nil {
		t.Fatal(err)
	}
	assertCurrent(t, owner, adaID, "", 0)
}

func TestAliasIsLearned(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	for i, item := range []struct {
		claim, subject, mention, text string
	}{
		{"Acme pays late", "Acme", "Acme", "Acme pays late"},
		{"Acme pays late", "Acme", "Acme Ltd", "Acme Ltd pays late"},
		{"Acme pays late", "Acme Ltd", "Acme Ltd", "Acme Ltd pays late"},
	} {
		if _, err := app.Extract(context.Background(), store, proposal(item.claim, item.subject, item.mention, "payment behavior", false), &scriptEmbed{model: "model-a"}, canned(120+i, item.text)); err != nil {
			t.Fatal(err)
		}
	}
	var aliases []string
	var subjects int
	if err := owner.QueryRow(context.Background(), `SELECT aliases, count(*) OVER () FROM memory.subjects WHERE user_id = $1`, adaID).Scan(&aliases, &subjects); err != nil {
		t.Fatal(err)
	}
	if !contains(aliases, "acme ltd") || subjects != 1 {
		t.Fatalf("aliases=%q subjects=%d", aliases, subjects)
	}

	t.Run("later batch item uses the learned alias", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		store := postgres.Facts{Pool: pgtest.App(t, owner)}
		if _, err := app.Extract(context.Background(), store, proposal("Acme pays late", "Acme", "Acme", "payment behavior", false), &scriptEmbed{model: "model-a"}, canned(122, "Acme pays late")); err != nil {
			t.Fatal(err)
		}
		prop := &scriptPropose{bodies: []string{`[{"claim":"Acme pays late","changes_behavior":true,"subject":"Acme","mention":"Acme Ltd","attribute":"payment behavior","many":false},{"claim":"Acme is based in Oslo","changes_behavior":true,"subject":"Acme Ltd","mention":"Acme Ltd","attribute":"office city","many":false}]`}}
		if _, err := app.Extract(context.Background(), store, prop, &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(0), axisVec(1)}}, canned(123, "Acme Ltd pays late and is based in Oslo")); err != nil {
			t.Fatal(err)
		}
		var subjects int
		if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM memory.subjects WHERE user_id = $1`, adaID).Scan(&subjects); err != nil {
			t.Fatal(err)
		}
		if subjects != 1 {
			t.Fatalf("subjects=%d, want 1", subjects)
		}
	})

	t.Run("pronoun is not an alias", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		store := postgres.Facts{Pool: pgtest.App(t, owner)}
		for i, item := range []struct {
			claim, mention, attribute, text string
		}{
			{"Rana likes tea", "Rana", "likes", "Rana likes tea"},
			{"Rana lives in Oslo", "she", "home city", "she lives in Oslo"},
		} {
			if _, err := app.Extract(context.Background(), store, proposal(item.claim, "Rana", item.mention, item.attribute, false), &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(i)}}, canned(123+i, item.text)); err != nil {
				t.Fatal(err)
			}
		}
		var aliases []string
		if err := owner.QueryRow(context.Background(), `SELECT aliases FROM memory.subjects WHERE user_id = $1 AND name = 'Rana'`, adaID).Scan(&aliases); err != nil {
			t.Fatal(err)
		}
		if len(aliases) != 0 {
			t.Fatalf("aliases=%q, want none", aliases)
		}
	})
}

func TestPromptNamesOnlyMentioned(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	seedUser(t, owner, ranaID, "Rana Ahmed")
	seedUser(t, owner, bobID, "Lee Park")
	disabled := "018f3b2c-7a10-7c4a-8e11-777777777777"
	seedUser(t, owner, disabled, "Rana Old")
	if _, err := owner.Exec(context.Background(), `UPDATE identity.users SET disabled_at = now() WHERE id = $1`, disabled); err != nil {
		t.Fatal(err)
	}
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	prop := &scriptPropose{bodies: []string{"[]"}}
	if _, err := app.Extract(context.Background(), store, prop, &scriptEmbed{model: "model-a"}, canned(130, "Rana said hello")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prop.prompt, "Rana Ahmed") || strings.Contains(prop.prompt, "Lee Park") || strings.Contains(prop.prompt, "Rana Old") {
		t.Fatalf("prompt=%q", prop.prompt)
	}

	t.Run("first twenty by name", func(t *testing.T) {
		owner := up(t)
		seedUser(t, owner, adaID, "Ada")
		for i := 0; i < 21; i++ {
			seedUser(t, owner, "018f3b2c-7a10-7c4a-8e11-"+fmt.Sprintf("%012x", i+1), "Rana "+string(rune('A'+i)))
		}
		prop := &scriptPropose{bodies: []string{"[]"}}
		if _, err := app.Extract(context.Background(), postgres.Facts{Pool: pgtest.App(t, owner)}, prop, &scriptEmbed{model: "model-a"}, canned(131, "Rana said hello")); err != nil {
			t.Fatal(err)
		}
		if strings.Count(prop.prompt, "Rana ") != 21 || strings.Contains(prop.prompt, "Rana U") {
			t.Fatalf("prompt=%q", prop.prompt)
		}
	})
}

func TestSameNameIsNotGuessed(t *testing.T) {
	owner := up(t)
	seedUser(t, owner, adaID, "Ada")
	first := "018f3b2c-7a10-7c4a-8e11-888888888888"
	second := "018f3b2c-7a10-7c4a-8e11-999999999999"
	seedUser(t, owner, first, "Alex Kim")
	seedUser(t, owner, second, "Alex Kim")
	ctx := context.Background()
	at := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
	for i, id := range []string{first, second} {
		subject := insertSubject(t, owner, adaID, "Alex Kim", id)
		if _, err := owner.Exec(ctx, keyedFactSQL, adaID, subject, "home city", false, "Alex Kim lives in "+[]string{"Paris", "Tokyo"}[i], hashBytes("Alex Kim lives in "+[]string{"Paris", "Tokyo"}[i]), at.Add(time.Duration(i)*time.Hour), axis(i), "model-a", sourceID, 140+i); err != nil {
			t.Fatal(err)
		}
	}
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	for i := 0; i < 2; i++ {
		if _, err := app.Extract(ctx, store, proposal("Alex lives in Oslo", "Alex Kim", "Alex Kim", "home city", false), &scriptEmbed{model: "model-a", vecs: [][]float32{axisVec(2)}}, canned(142+i, "Alex Kim lives in Oslo")); err != nil {
			t.Fatal(err)
		}
	}
	var linked, unlinked int
	if err := owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE identity_id IS NOT NULL), count(*) FILTER (WHERE identity_id IS NULL) FROM memory.subjects WHERE user_id = $1 AND name = 'Alex Kim'`, adaID).Scan(&linked, &unlinked); err != nil {
		t.Fatal(err)
	}
	if linked != 2 || unlinked != 1 {
		t.Fatalf("linked=%d unlinked=%d, want 2 1", linked, unlinked)
	}
	var activeLinked int
	var unlinkedID, factSubject string
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM memory.facts WHERE user_id = $1 AND invalid_at IS NULL AND subject_id IN (SELECT id FROM memory.subjects WHERE user_id = $1 AND identity_id IS NOT NULL)`, adaID).Scan(&activeLinked); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT id::text FROM memory.subjects WHERE user_id = $1 AND name = 'Alex Kim' AND identity_id IS NULL`, adaID).Scan(&unlinkedID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT subject_id::text FROM memory.facts WHERE user_id = $1 AND claim = 'Alex lives in Oslo' AND invalid_at IS NULL`, adaID).Scan(&factSubject); err != nil {
		t.Fatal(err)
	}
	if activeLinked != 2 || factSubject != unlinkedID {
		t.Fatalf("active linked=%d fact subject=%q, want 2 and %q", activeLinked, factSubject, unlinkedID)
	}
}

const keyedFactSQL = `
	INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, last_confirmed_at, embedding, embedding_model, source_kind, source_id, source_seq, created_at, subject_id, attribute, many)
	VALUES ($1, 'tool', $5, $6, $7, $7, $8::halfvec(1024), $9, 'chat', $10, $11, $7, $2, $3, $4)`

func proposal(claim, subject, mention, attribute string, many bool) *scriptPropose {
	return &scriptPropose{bodies: []string{`[{"claim":"` + claim + `","changes_behavior":true,"subject":"` + subject + `","mention":"` + mention + `","attribute":"` + attribute + `","many":` + map[bool]string{true: "true", false: "false"}[many] + `}]`}}
}

func hashBytes(claim string) []byte {
	hash := domain.ClaimHash(claim)
	return hash[:]
}

func cosineVec(cosine float32) []float32 {
	v := axisVec(0)
	v[0] = cosine
	v[1] = float32(math.Sqrt(1 - float64(cosine)*float64(cosine)))
	return v
}

func TestCosineVec(t *testing.T) {
	for _, cosine := range []float32{0.96, 0.97} {
		v := cosineVec(cosine)
		axis := axisVec(0)
		var dot, squaredLength float64
		for i := range v {
			dot += float64(v[i]) * float64(axis[i])
			squaredLength += float64(v[i]) * float64(v[i])
		}
		norm := math.Sqrt(squaredLength)
		if float32(dot) != cosine || math.Abs(norm-1) > 1e-6 {
			t.Fatalf("vector dot=%f norm=%f, want cosine=%f and unit length", dot, norm, cosine)
		}
	}
}

func seedUser(t *testing.T, owner *pgxpool.Pool, id, name string) {
	t.Helper()
	if _, err := owner.Exec(context.Background(), `INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at) SELECT $1::uuid, replace($1::uuid::text, '-', '') || '@example.com', decode(md5($1::uuid::text) || md5($1::uuid::text), 'hex'), 'test', $2, id, now() FROM identity.roles WHERE key = 'owner' ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name`, id, name); err != nil {
		t.Fatal(err)
	}
}

func insertSubject(t *testing.T, owner *pgxpool.Pool, user, name, identityID string) string {
	t.Helper()
	var id string
	if err := owner.QueryRow(context.Background(), `INSERT INTO memory.subjects (user_id, name, aliases, identity_kind, identity_id, created_at) VALUES ($1, $2, '{}', CASE WHEN $3 = '' THEN NULL ELSE 'person' END, NULLIF($3, '')::uuid, now()) RETURNING id::text`, user, name, identityID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func appTx(t *testing.T, owner *pgxpool.Pool, user string) pgx.Tx {
	t.Helper()
	tx, err := pgtest.App(t, owner).Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tx.Rollback(context.Background())
	})
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true)`, user); err != nil {
		t.Fatal(err)
	}
	return tx
}

func assertCurrent(t *testing.T, owner *pgxpool.Pool, user, claim string, want int) {
	t.Helper()
	var rows int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM memory.facts WHERE user_id = $1 AND invalid_at IS NULL AND ($2 = '' OR claim = $2)`, user, claim).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != want {
		t.Fatalf("active %q=%d, want %d", claim, rows, want)
	}
}

func assertCode(t *testing.T, err error, want string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != want {
		t.Fatalf("error=%v code=%v, want %s", err, pgErr, want)
	}
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
