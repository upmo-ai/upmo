//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// An open needs task:create for the task row and task:edit for its open event.
// A caller without task:edit gets ErrAccess, which the route answers 403, and
// the rolled-back transaction leaves no task, event or run row.
func TestOpenWithoutEditIsRefused(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient}
	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa44"
	var caller app.Access
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, allowAgents(agentID), &caller)
	const goal = "Open with a narrow allow list"

	for _, tc := range []struct {
		name       string
		access     app.Access
		wantErr    error
		wantStatus int
		wantTasks  int
		wantEvents int
		wantRuns   int
	}{
		{
			name:       "member with create and view",
			access:     app.Access{UserID: otherUser, Allow: "task:create,task:view"},
			wantErr:    app.ErrAccess,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "member with view only",
			access:     app.Access{UserID: otherUser, Allow: "task:view"},
			wantErr:    app.ErrAccess,
			wantStatus: http.StatusForbidden,
		},
		{
			// errors.Is(nil, nil) is true, so the full allow list wants no error.
			name:       "owner with create, view and edit",
			access:     ownerAccess,
			wantStatus: http.StatusCreated,
			wantTasks:  4, wantEvents: 4, wantRuns: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, manualErr := app.ApplyTransition(ctx, store, tc.access, "", domain.Input{Kind: domain.Open, Goal: goal})
			_, autoErr := store.OpenAuto(ctx, tc.access, app.AutoOpenInput{
				Goal:       goal,
				AgentID:    agentID,
				Budget:     domain.DefaultBudget,
				OpenKey:    uuid.NewString(),
				OpenDigest: strings.Repeat("a", 64),
			})
			if !errors.Is(manualErr, tc.wantErr) || !errors.Is(autoErr, tc.wantErr) {
				t.Errorf("open = %v, auto-run open = %v, want %v", manualErr, autoErr, tc.wantErr)
			}

			caller = tc.access
			for _, body := range []string{
				`{"goal":"` + goal + `"}`,
				`{"goal":"` + goal + `","auto_run":true,"agent_id":"` + agentID + `"}`,
			} {
				req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
				req.Header.Set("Idempotency-Key", uuid.NewString())
				rec := httptest.NewRecorder()
				served.ServeHTTP(rec, req)
				got := strings.TrimSpace(rec.Body.String())
				if rec.Code != tc.wantStatus {
					t.Errorf("POST /api/tasks %s = %d %s, want %d", body, rec.Code, got, tc.wantStatus)
				}
				if tc.wantErr != nil && got != `{"error":"unauthorized"}` {
					t.Errorf("POST /api/tasks %s body = %s, want unauthorized", body, got)
				}
			}

			var tasks, events, runs int
			if err := owner.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM tasks.tasks WHERE owner_user_id = $1::uuid),
				       (SELECT count(*) FROM tasks.task_events
				        JOIN tasks.tasks ON tasks.tasks.id = task_events.task_id
				        WHERE tasks.tasks.owner_user_id = $1::uuid),
				       (SELECT count(*) FROM tasks.runs
				        JOIN tasks.tasks ON tasks.tasks.id = runs.task_id
				        WHERE tasks.tasks.owner_user_id = $1::uuid)`,
				tc.access.UserID).Scan(&tasks, &events, &runs); err != nil {
				t.Fatal(err)
			}
			if tasks != tc.wantTasks || events != tc.wantEvents || runs != tc.wantRuns {
				t.Errorf("rows for %s tasks=%d events=%d runs=%d, want %d %d %d", tc.access.UserID, tasks, events, runs, tc.wantTasks, tc.wantEvents, tc.wantRuns)
			}
		})
	}
}
