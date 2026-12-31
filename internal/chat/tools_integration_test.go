//go:build integration

package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/kernel"
	"github.com/upmo-ai/upmo/internal/memory"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	toolsTeamA = "018f3b2c-7a10-7c4a-8e11-dddddddddd01"
	toolsTeamB = "018f3b2c-7a10-7c4a-8e11-dddddddddd02"
)

// rigActionTools wires the real Postgres-backed tasks, agents, and memory
// stores into chat.ActionTools. It relies on chat's narrowed Access passed by
// the direct tool handlers so any regression in narrowing leaks directly into
// real Postgres RLS.
type rigActionTools struct {
	tasks  tasks.Store
	agents agents.Store
	memory memory.Facts
}

func (t rigActionTools) ListTasks(ctx context.Context, access chat.Access, _ chat.AccessScope, limit int) ([]chat.TaskItem, error) {
	rows, err := tasks.ListTasks(ctx, t.tasks, tasks.Access{
		UserID:     access.UserID,
		Allow:      access.Allow,
		Teams:      access.Teams,
		SharedView: access.SharedView,
		SharedEdit: access.SharedEdit,
	})
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]chat.TaskItem, 0, len(rows))
	for _, row := range rows {
		out = append(out, chat.TaskItem{
			ID:        row.ID,
			Title:     row.Title,
			Status:    string(row.Status),
			Phase:     string(row.Phase),
			UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

func (t rigActionTools) OpenTask(ctx context.Context, access chat.Access, _ chat.AccessScope, in chat.NewTaskInput) (chat.TaskItem, error) {
	created, err := tasks.OpenTask(ctx, t.tasks, nil, tasks.Access{
		UserID:     access.UserID,
		Allow:      access.Allow,
		Teams:      access.Teams,
		SharedView: access.SharedView,
		SharedEdit: access.SharedEdit,
	}, tasks.Opening{Goal: in.Goal})
	if err != nil {
		return chat.TaskItem{}, err
	}
	return chat.TaskItem{
		ID:     created.ID,
		Title:  created.Goal,
		Status: string(created.Status),
		Phase:  string(created.Status),
	}, nil
}

// CheckStartTask is the production allow-list check.
func (t rigActionTools) CheckStartTask(_ context.Context, access chat.Access, _ chat.AccessScope) error {
	allow := strings.Split(access.Allow, ",")
	for _, need := range []string{"task:create", "task:edit", "task:view"} {
		if !slices.Contains(allow, need) {
			return tasks.ErrAccess
		}
	}
	return nil
}

// StartTask makes the production calls with a gate that is always ready.
func (t rigActionTools) StartTask(ctx context.Context, access chat.Access, scope chat.AccessScope, in chat.StartTaskInput) (chat.StartedTask, error) {
	if err := t.CheckStartTask(ctx, access, scope); err != nil {
		return chat.StartedTask{}, err
	}
	taskAccess := tasks.Access{UserID: access.UserID, Allow: access.Allow, Teams: access.Teams, SharedView: access.SharedView, SharedEdit: access.SharedEdit}
	digest, err := tasks.AutoOpenDigest(in.Goal, in.AgentID, tasks.DefaultBudget)
	if err != nil {
		return chat.StartedTask{}, err
	}
	res, found, err := tasks.ReplayAutoOpen(ctx, t.tasks, taskAccess, in.OpenKey, digest)
	if err != nil {
		return chat.StartedTask{}, err
	}
	if !found {
		gate := tasks.AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (tasks.PlanApproval, bool, error) { return "risky", true, nil }}
		res, err = tasks.OpenAutoChecked(ctx, t.tasks, gate, taskAccess, tasks.AutoOpenInput{Goal: in.Goal, AgentID: in.AgentID, Budget: tasks.DefaultBudget, OpenKey: in.OpenKey, OpenDigest: digest})
		if err != nil {
			return chat.StartedTask{}, err
		}
	}
	return chat.StartedTask{ID: res.Task.ID, Status: string(tasks.Planning), Goal: in.Goal, AgentID: in.AgentID, Budget: tasks.DefaultBudget}, nil
}

func (t rigActionTools) SaveMemory(ctx context.Context, userID, claim string) (string, error) {
	return memory.AddFact(ctx, t.memory, userID, claim, time.Now().UTC())
}

func (t rigActionTools) ListAgents(ctx context.Context, access chat.Access, _ chat.AccessScope) ([]chat.AgentItem, error) {
	rows, err := agents.ListAgents(ctx, t.agents, agents.Access{
		UserID: access.UserID,
		Allow:  "agent:view",
		Teams:  access.Teams,
	})
	if err != nil {
		return nil, err
	}
	out := make([]chat.AgentItem, 0, len(rows))
	for _, a := range rows {
		if !a.Enabled || !a.Share.CanUse {
			continue
		}
		out = append(out, chat.AgentItem{
			ID:          a.ID,
			Name:        a.Name,
			Description: a.Description,
		})
	}
	return out, nil
}

func (t rigActionTools) CreateAutomation(ctx context.Context, access chat.Access, _ chat.AccessScope, in chat.AutomationInput) (string, string, error) {
	taskAccess := tasks.Access{
		UserID:     access.UserID,
		Allow:      access.Allow,
		Teams:      access.Teams,
		SharedView: access.SharedView,
		SharedEdit: access.SharedEdit,
	}
	templateID, err := tasks.SaveTemplate(ctx, t.tasks, taskAccess, "", tasks.Template{
		Goal:    in.Goal,
		AgentID: in.AgentID,
		Budget:  int64(in.BudgetCents) * kernel.MicroUSDPerCent,
	})
	if err != nil {
		return "", "", err
	}
	zone, err := identity.PersonTimeZone(ctx, t.tasks.Pool, access.UserID)
	if err != nil {
		return "", "", err
	}
	automationID, err := tasks.SaveAutomation(ctx, t.tasks, taskAccess, tasks.NewAutomation{TemplateID: templateID, Name: in.Name, Kind: in.Kind, Spec: in.Spec, TimeZone: zone})
	if err != nil {
		return "", "", err
	}
	return templateID, automationID, nil
}

func newToolsRig(t *testing.T) (*rig, rigActionTools) {
	t.Helper()
	return newToolsRigWith(t, app.ReplyConfig{})
}

// newToolsRigWith is newToolsRig with a reply config.
func newToolsRigWith(t *testing.T, cfg app.ReplyConfig) (*rig, rigActionTools) {
	t.Helper()
	r := newRig(t, cfg)
	ctx := context.Background()
	if err := migrate.Up(ctx, r.owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	tools := rigActionTools{
		tasks:  tasks.NewStore(r.pool, pgtest.Runner(t, r.owner), r.work),
		agents: r.agents,
		memory: memory.NewFacts(r.pool),
	}
	r.deps.Tools = tools
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
	return r, tools
}

func seedToolsIdentity(t *testing.T, r *rig) {
	t.Helper()
	ctx := context.Background()
	for _, u := range []struct{ id, email, role string }{
		{ownerUser, "tools-owner@example.com", "owner"},
		{otherUser, "tools-other@example.com", "member"},
	} {
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			ON CONFLICT (id) DO NOTHING`, u.id, u.email, u.role); err != nil {
			t.Fatal(err)
		}
	}
	for _, team := range []struct{ id, name string }{
		{toolsTeamA, "Team A"},
		{toolsTeamB, "Team B"},
	} {
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO identity.teams (id, name) VALUES ($1::uuid, $2) ON CONFLICT (id) DO NOTHING`,
			team.id, team.name); err != nil {
			t.Fatal(err)
		}
		for _, userID := range []string{ownerUser, otherUser} {
			if _, err := r.owner.Exec(ctx, `
				INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING`,
				team.id, userID); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestInProcessUpmoToolsRespectAuthorNarrowedRLS(t *testing.T) {
	r, tools := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()

	// Seed Team A task, Team B task, and a private cross-shared task (all owned by otherUser
	// so visibility/share rules govern whether ownerUser sees them).
	otherTaskAccess := tasks.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "," + toolsTeamB + "}"}
	taskA, err := tasks.OpenTask(ctx, tools.tasks, nil, otherTaskAccess, tasks.Opening{Goal: "Team A task"})
	if err != nil {
		t.Fatal(err)
	}
	taskB, err := tasks.OpenTask(ctx, tools.tasks, nil, otherTaskAccess, tasks.Opening{Goal: "Team B task"})
	if err != nil {
		t.Fatal(err)
	}
	taskShared, err := tasks.OpenTask(ctx, tools.tasks, nil, otherTaskAccess, tasks.Opening{Goal: "Cross shared task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET visibility = 'team', visibility_team_id = $2::uuid WHERE id = $1::uuid`, taskA.ID, toolsTeamA); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET visibility = 'team', visibility_team_id = $2::uuid WHERE id = $1::uuid`, taskB.ID, toolsTeamB); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('task', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, taskShared.ID, ownerUser, otherUser); err != nil {
		t.Fatal(err)
	}

	// Seed an enabled Team A agent, a disabled Team A agent, and an enabled Team B agent.
	adminAgentAccess := agents.Access{
		UserID: otherUser,
		Allow:  "agent:create,agent:view,agent:edit,settings:manage",
		Teams:  "{" + toolsTeamA + "," + toolsTeamB + "}",
	}
	agentA, err := agents.CreateAgent(ctx, r.agents, nil, adminAgentAccess, agents.AgentFields{
		Name:        "Team A Agent",
		Description: "Helps Team A",
		Enabled:     true,
		Visibility:  agents.VisibilityTeam,
		TeamIDs:     []string{toolsTeamA},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = agents.CreateAgent(ctx, r.agents, nil, adminAgentAccess, agents.AgentFields{
		Name:        "Disabled Team A Agent",
		Description: "Off",
		Enabled:     false,
		Visibility:  agents.VisibilityTeam,
		TeamIDs:     []string{toolsTeamA},
	})
	if err != nil {
		t.Fatal(err)
	}
	agentB, err := agents.CreateAgent(ctx, r.agents, nil, adminAgentAccess, agents.AgentFields{
		Name:        "Team B Agent",
		Description: "Helps Team B",
		Enabled:     true,
		Visibility:  agents.VisibilityTeam,
		TeamIDs:     []string{toolsTeamB},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Give ownerUser membership in BOTH Team A and Team B plus an explicit share on taskShared.
	ownerFull := chat.Access{
		UserID:     ownerUser,
		Allow:      "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,agent:view,settings:manage",
		Teams:      "{" + toolsTeamA + "," + toolsTeamB + "}",
		SharedView: "{" + taskShared.ID + "}",
		SharedEdit: "{" + taskShared.ID + "}",
	}
	r.setAccess(ownerUser, ownerFull)

	// Open a chat and set it to visibility = 'team', visibility_team_id = Team A.
	chatID := r.open()
	if _, err := r.owner.Exec(ctx, `UPDATE chat.chats SET visibility = 'team', visibility_team_id = $2::uuid WHERE id = $1::uuid`, chatID, toolsTeamA); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, chatID, "list what I can see", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	job1 := r.lastJob()
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil,
				stubTool{ID: "t1", Name: "list_tasks", Args: `{"limit":20}`},
				stubTool{ID: "a1", Name: "list_agents", Args: `{}`},
			)
			return
		}
		s.delta("listed")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(job1, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.jobs()[1], 1); err != nil {
		t.Fatal(err)
	}

	calls := r.stub.seen()
	if len(calls) != 2 {
		t.Fatalf("gateway calls = %d, want 2", len(calls))
	}
	// save_memory must not be offered in a team-shared chat.
	for _, tool := range calls[0].Tools {
		if tool.Name == "save_memory" {
			t.Fatalf("save_memory offered in team-shared chat: %+v", calls[0].Tools)
		}
	}

	var tasksOut []chat.TaskItem
	var agentsOut []chat.AgentItem
	for _, msg := range calls[1].Messages {
		if msg.Role != "tool" {
			continue
		}
		switch msg.ToolName {
		case "list_tasks":
			if err := json.Unmarshal([]byte(msg.Text), &tasksOut); err != nil {
				t.Fatalf("list_tasks output = %q (%v)", msg.Text, err)
			}
		case "list_agents":
			if err := json.Unmarshal([]byte(msg.Text), &agentsOut); err != nil {
				t.Fatalf("list_agents output = %q (%v)", msg.Text, err)
			}
		}
	}

	if len(tasksOut) != 1 || tasksOut[0].ID != taskA.ID || tasksOut[0].Title != "Team A task" {
		t.Fatalf("list_tasks in Team A chat = %+v, want only Team A task %s (must exclude Team B %s and cross-shared %s)",
			tasksOut, taskA.ID, taskB.ID, taskShared.ID)
	}
	if len(agentsOut) != 1 || agentsOut[0].ID != agentA.ID || agentsOut[0].Name != "Team A Agent" {
		t.Fatalf("list_agents in Team A chat = %+v, want only enabled Team A agent %s (must exclude Team B %s and disabled)",
			agentsOut, agentA.ID, agentB.ID)
	}

	// Switch the chat to visibility = 'everyone': team-private items from both
	// Team A and Team B must be excluded.
	if _, err := r.owner.Exec(ctx, `UPDATE chat.chats SET visibility = 'everyone', visibility_team_id = NULL WHERE id = $1::uuid`, chatID); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, chatID, "list in everyone chat", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 3 {
			s.doneCalls("m1", 1, 1, nil,
				stubTool{ID: "t2", Name: "list_tasks", Args: `{}`},
				stubTool{ID: "a2", Name: "list_agents", Args: `{}`},
			)
			return
		}
		s.delta("listed everyone")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	calls = r.stub.seen()
	lastMsgs := calls[len(calls)-1].Messages
	var everyoneTasks []chat.TaskItem
	var everyoneAgents []chat.AgentItem
	for _, msg := range lastMsgs {
		if msg.Role != "tool" {
			continue
		}
		switch msg.ToolID {
		case "t2":
			if err := json.Unmarshal([]byte(msg.Text), &everyoneTasks); err != nil {
				t.Fatalf("everyone list_tasks output = %q (%v)", msg.Text, err)
			}
		case "a2":
			if err := json.Unmarshal([]byte(msg.Text), &everyoneAgents); err != nil {
				t.Fatalf("everyone list_agents output = %q (%v)", msg.Text, err)
			}
		}
	}
	if len(everyoneTasks) != 0 {
		t.Fatalf("everyone chat list_tasks leaked team tasks: %+v", everyoneTasks)
	}
	if len(everyoneAgents) != 0 {
		t.Fatalf("everyone chat list_agents leaked team agents: %+v", everyoneAgents)
	}
}

func TestMutatingUpmoToolsHoldByDefaultAndExecuteWithAllowance(t *testing.T) {
	r, tools := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()

	ownerFull := chat.Access{
		UserID: ownerUser,
		Allow:  "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,automation:create,automation:view,automation:edit,agent:create,agent:view,agent:edit",
		Teams:  "{" + toolsTeamA + "}",
	}
	r.setAccess(ownerUser, ownerFull)

	agent, err := agents.CreateAgent(ctx, r.agents, nil, agents.Access{
		UserID: ownerUser,
		Allow:  ownerFull.Allow,
		Teams:  ownerFull.Teams,
	}, agents.AgentFields{
		Name:    "Ops",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	chatID := r.open()

	// 1. Without an allowance, open_task pauses for its author to approve.
	if err := app.Say(ctx, r.store, ownerFull, chatID, "open a task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "open1", Name: "open_task", Args: `{"goal":"Prepare Q4 deck"}`})
			return
		}
		s.delta("created")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 1 || r.runRow(r.lastJob().Args.ReplyID).State != "waiting" {
		t.Fatalf("unallowed open_task lines = %+v run = %+v, want waiting", lines, r.runRow(r.lastJob().Args.ReplyID))
	}
	var taskCount int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks`).Scan(&taskCount); err != nil || taskCount != 0 {
		t.Fatalf("tasks after held open_task = %d (%v), want 0", taskCount, err)
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if err := app.ApproveHold(ctx, r.store, ownerFull, chatID, holdID, true); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if got := r.lines(chatID); len(got) != 2 || got[1].Status != "done" || got[1].Body != "created" {
		t.Fatalf("approved hold reply = %+v", got)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal = 'Prepare Q4 deck'`).Scan(&taskCount); err != nil || taskCount != 1 {
		t.Fatalf("approved task count = %d (%v)", taskCount, err)
	}

	// 2. Grant "Allow for this chat" for open_task and save_memory: both execute and persist.
	if err := r.store.AllowToolForChat(ctx, ownerFull, chatID, "open_task"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.AllowToolForChat(ctx, ownerFull, chatID, "save_memory"); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, chatID, "open and remember", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	callStart := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		if call == callStart+1 {
			s.doneCalls("m1", 1, 1, nil,
				stubTool{ID: "open2", Name: "open_task", Args: `{"goal":"Ship Q4 report"}`},
				stubTool{ID: "mem1", Name: "save_memory", Args: `{"claim":"Prefers ISO dates"}`},
			)
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}

	var gotOwner, gotGoal, gotStatus string
	if err := r.owner.QueryRow(ctx, `SELECT owner_user_id::text, goal, status FROM tasks.tasks WHERE goal = 'Ship Q4 report'`).Scan(&gotOwner, &gotGoal, &gotStatus); err != nil {
		t.Fatalf("task row missing after allowed open_task: %v", err)
	}
	if gotOwner != ownerUser || gotGoal != "Ship Q4 report" || gotStatus != "Preparing" {
		t.Fatalf("task row = owner=%s goal=%q status=%q", gotOwner, gotGoal, gotStatus)
	}

	var factUser, factClaim, factTrust string
	if err := r.owner.QueryRow(ctx, `SELECT user_id::text, claim, trust FROM memory.facts`).Scan(&factUser, &factClaim, &factTrust); err != nil {
		t.Fatalf("memory fact missing after allowed save_memory: %v", err)
	}
	if factUser != ownerUser || factClaim != "Prefers ISO dates" || factTrust != "user" {
		t.Fatalf("fact row = user=%s claim=%q trust=%q", factUser, factClaim, factTrust)
	}
	var privateRead bool
	if err := r.owner.QueryRow(ctx, `SELECT private_read FROM chat.chats WHERE id = $1::uuid`, chatID).Scan(&privateRead); err != nil || !privateRead {
		t.Fatalf("chat.private_read = %v (%v), want true after save_memory", privateRead, err)
	}

	// 3. Even with an allowance row manually inserted for create_automation,
	// calling create_automation still holds and creates neither a template nor an automation.
	if err := r.store.AllowToolForChat(ctx, ownerFull, chatID, "create_automation"); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, chatID, "create an automation", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{
			ID:   "auto1",
			Name: "create_automation",
			Args: fmt.Sprintf(`{"goal":"Weekly digest","name":"Weekly digest","agent_id":%q,"kind":"cron","spec":"0 9 * * 1","budget_cents":500}`, agent.ID),
		})
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	lines = r.lines(chatID)
	if r.runRow(r.lastJob().Args.ReplyID).State != "waiting" {
		t.Fatalf("create_automation with allowance run = %+v, want waiting", r.runRow(r.lastJob().Args.ReplyID))
	}
	var tplCount, autoCount int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.templates`).Scan(&tplCount); err != nil || tplCount != 0 {
		t.Fatalf("templates after held create_automation = %d (%v), want 0", tplCount, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.automations`).Scan(&autoCount); err != nil || autoCount != 0 {
		t.Fatalf("automations after held create_automation = %d (%v), want 0", autoCount, err)
	}

	// 4. Verify CreateAutomation itself persists template + automation under narrowed RLS
	// once executed after approval.
	if _, err := r.owner.Exec(ctx, `UPDATE identity.workspace SET time_zone = 'Asia/Dhaka'`); err != nil {
		t.Fatal(err)
	}
	var personZone *string
	if err := r.owner.QueryRow(ctx, `SELECT time_zone FROM identity.users WHERE id = $1::uuid`, ownerUser).Scan(&personZone); err != nil || personZone != nil {
		t.Fatalf("person zone = %v, %v; want NULL", personZone, err)
	}
	tplID, autoID, err := tools.CreateAutomation(ctx, ownerFull, chat.AccessScope{}, chat.AutomationInput{
		Goal:        "Weekly digest",
		Name:        "Weekly digest",
		AgentID:     agent.ID,
		Kind:        "cron",
		Spec:        "0 9 * * 1",
		BudgetCents: 500,
	})
	if err != nil || tplID == "" || autoID == "" {
		t.Fatalf("CreateAutomation = tpl=%q auto=%q err=%v", tplID, autoID, err)
	}
	var savedBudget int64
	if err := r.owner.QueryRow(ctx, `SELECT budget FROM tasks.templates WHERE id = $1::uuid`, tplID).Scan(&savedBudget); err != nil {
		t.Fatal(err)
	}
	if savedBudget != 5_000_000 {
		t.Fatalf("template budget = %d, want 5000000", savedBudget)
	}
	var name, mode, zone string
	if err := r.owner.QueryRow(ctx, `SELECT name, mode, time_zone FROM tasks.automations WHERE id = $1::uuid`, autoID).Scan(&name, &mode, &zone); err != nil {
		t.Fatal(err)
	}
	if name != "Weekly digest" || mode != "off" || zone != "Asia/Dhaka" {
		t.Fatalf("automation = name:%q mode:%q zone:%q", name, mode, zone)
	}
	// The person's own zone wins over the workspace's.
	if _, err := r.owner.Exec(ctx, `UPDATE identity.users SET time_zone = 'Europe/Berlin' WHERE id = $1::uuid`, ownerUser); err != nil {
		t.Fatal(err)
	}
	if own, err := identity.PersonTimeZone(ctx, r.pool, ownerUser); err != nil || own != "Europe/Berlin" {
		t.Fatalf("person zone = %q %v, want Europe/Berlin", own, err)
	}

	// 5. Verify save_memory refuses if the chat becomes shared mid-round.
	chat2 := r.open()
	if err := r.store.AllowToolForChat(ctx, ownerFull, chat2, "save_memory"); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, chat2, "remember this", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	callStart = len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		if call == callStart+1 {
			if _, err := r.owner.Exec(ctx, `
				INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
				VALUES ('chat', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, chat2, otherUser, ownerUser); err != nil {
				t.Error(err)
				return
			}
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "mem2", Name: "save_memory", Args: `{"claim":"Should not save"}`})
			return
		}
		s.delta("refused")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var toolBody string
	var isError bool
	if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE chat_id = $1::uuid AND role = 'tool' AND tool_name = 'save_memory'`, chat2).Scan(&toolBody, &isError); err != nil {
		t.Fatal(err)
	}
	if !isError || !strings.Contains(toolBody, "private tool unavailable in shared chat") {
		t.Fatalf("save_memory mid-round share = body=%q isError=%v", toolBody, isError)
	}
	var unsaved int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM memory.facts WHERE claim = 'Should not save'`).Scan(&unsaved); err != nil || unsaved != 0 {
		t.Fatalf("unsaved fact count = %d (%v), want 0", unsaved, err)
	}
}

func TestTaintedHoldApprovalDoesNotCreateAllowance(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "repeat this task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	callStart := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		switch call {
		case callStart + 1, callStart + 2:
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: fmt.Sprintf("task%d", call-callStart), Name: "open_task", Args: `{"goal":"Tainted approval task"}`})
		default:
			s.delta("done")
			s.done("m1", 1, 1, nil)
		}
	})
	firstJob := r.lastJob()
	if err := r.run(firstJob, 1); err != nil {
		t.Fatal(err)
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.chats SET tainted = true WHERE id = $1::uuid`, chatID); err != nil {
		t.Fatal(err)
	}
	if err := app.ApproveHold(ctx, r.store, ownerFull, chatID, holdID, true); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var allowanceCount, taskCount, pendingCount int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.tool_allowances WHERE chat_id = $1::uuid AND user_id = $2::uuid AND tool = 'open_task'`, chatID, ownerUser).Scan(&allowanceCount); err != nil || allowanceCount != 0 {
		t.Fatalf("tainted open_task allowances = %d (%v), want 0", allowanceCount, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal = 'Tainted approval task'`).Scan(&taskCount); err != nil || taskCount != 1 {
		t.Fatalf("executed tasks = %d (%v), want 1", taskCount, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&pendingCount); err != nil || pendingCount != 1 {
		t.Fatalf("pending identical-call holds = %d (%v), want 1", pendingCount, err)
	}
	if row := r.runRow(firstJob.Args.ReplyID); row.State != "waiting" {
		t.Fatalf("run after repeated call = %+v, want waiting", row)
	}
}

func TestCreateAutomationHoldApprovalDoesNotCreateAllowance(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,automation:create,automation:view,automation:edit,agent:create,agent:view,agent:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	agent, err := agents.CreateAgent(ctx, r.agents, nil, agents.Access{UserID: ownerUser, Allow: ownerFull.Allow, Teams: ownerFull.Teams}, agents.AgentFields{Name: "Ops", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "repeat this automation", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	args := fmt.Sprintf(`{"goal":"Weekly digest","name":"Weekly digest","agent_id":%q,"kind":"cron","spec":"0 9 * * 1","budget_cents":500}`, agent.ID)
	callStart := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		switch call {
		case callStart + 1, callStart + 2:
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: fmt.Sprintf("automation%d", call-callStart), Name: "create_automation", Args: args})
		default:
			s.delta("done")
			s.done("m1", 1, 1, nil)
		}
	})
	firstJob := r.lastJob()
	if err := r.run(firstJob, 1); err != nil {
		t.Fatal(err)
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if err := app.ApproveHold(ctx, r.store, ownerFull, chatID, holdID, true); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var allowanceCount, templateCount, automationCount, pendingCount int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.tool_allowances WHERE chat_id = $1::uuid AND user_id = $2::uuid AND tool = 'create_automation'`, chatID, ownerUser).Scan(&allowanceCount); err != nil || allowanceCount != 0 {
		t.Fatalf("create_automation allowances = %d (%v), want 0", allowanceCount, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.templates WHERE goal = 'Weekly digest'`).Scan(&templateCount); err != nil || templateCount != 1 {
		t.Fatalf("created templates = %d (%v), want 1", templateCount, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.automations`).Scan(&automationCount); err != nil || automationCount != 1 {
		t.Fatalf("created automations = %d (%v), want 1", automationCount, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&pendingCount); err != nil || pendingCount != 1 {
		t.Fatalf("pending identical-call holds = %d (%v), want 1", pendingCount, err)
	}
	if row := r.runRow(firstJob.Args.ReplyID); row.State != "waiting" {
		t.Fatalf("run after repeated call = %+v, want waiting", row)
	}
}

func TestWaitingRunSurvivesActiveEditorUserShare(t *testing.T) {
	r, ownerFull, chatID, replyID := waitingRunThroughShare(t, false)
	if err := app.Say(context.Background(), r.store, ownerFull, chatID, "owner says", app.Picks{}); !errors.Is(err, app.ErrBusy) {
		t.Fatalf("owner Say while user-shared run waits = %v, want ErrBusy", err)
	}
	if row := r.runRow(replyID); row.State != "waiting" {
		t.Fatalf("user-shared run after owner Say = %+v, want waiting", row)
	}
}

func TestWaitingRunSurvivesActiveEditorRoleShare(t *testing.T) {
	r, ownerFull, chatID, replyID := waitingRunThroughShare(t, true)
	if err := app.Say(context.Background(), r.store, ownerFull, chatID, "owner says", app.Picks{}); !errors.Is(err, app.ErrBusy) {
		t.Fatalf("owner Say while role-shared run waits = %v, want ErrBusy", err)
	}
	if row := r.runRow(replyID); row.State != "waiting" {
		t.Fatalf("role-shared run after owner Say = %+v, want waiting", row)
	}
}

func waitingRunThroughShare(t *testing.T, roleShare bool) (*rig, chat.Access, string, string) {
	t.Helper()
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if roleShare {
		_, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, grantee_role_id, level, granted_by) VALUES ('chat', $1::uuid, (SELECT role_id FROM identity.users WHERE id = $2::uuid), 'editor', $3::uuid)`, chatID, otherUser, ownerUser)
		if err != nil {
			t.Fatal(err)
		}
	} else if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	other := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit,task:create,task:view,task:edit", SharedView: "{" + chatID + "}", SharedEdit: "{" + chatID + "}"}
	r.setAccess(otherUser, other)
	if err := app.Say(ctx, r.store, other, chatID, "author line", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "shared", Name: "open_task", Args: `{"goal":"Shared author task"}`})
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	if row := r.runRow(job.Args.ReplyID); row.State != "waiting" {
		t.Fatalf("author run = %+v, want waiting", row)
	}
	return r, ownerFull, chatID, job.Args.ReplyID
}

func TestTeamVisibilityDoesNotPreserveWaitingRunAfterEditorShareRemoved(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if _, err := r.owner.Exec(ctx, `UPDATE chat.chats SET visibility = 'team', visibility_team_id = $2::uuid WHERE id = $1::uuid`, chatID, toolsTeamA); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	other := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}", SharedView: "{" + chatID + "}", SharedEdit: "{" + chatID + "}"}
	r.setAccess(otherUser, other)
	if err := app.Say(ctx, r.store, other, chatID, "author line", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "team-share", Name: "open_task", Args: `{"goal":"Team share task"}`})
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	if row := r.runRow(job.Args.ReplyID); row.State != "waiting" {
		t.Fatalf("author run = %+v, want waiting", row)
	}
	if _, err := r.owner.Exec(ctx, `DELETE FROM identity.shares WHERE object_type = 'chat' AND object_id = $1::uuid AND user_id = $2::uuid`, chatID, otherUser); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, chatID, "owner says", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	if row := r.runRow(job.Args.ReplyID); row.State != "failed" || !row.HistoryNil {
		t.Fatalf("run after share removal = %+v, want failed with cleared history", row)
	}
	var failClass string
	if err := r.owner.QueryRow(ctx, `SELECT attempts -> 0 ->> 'class' FROM chat.lines WHERE id = $1::uuid`, job.Args.ReplyID).Scan(&failClass); err != nil || failClass != "access" {
		t.Fatalf("failed run class = %q: %v", failClass, err)
	}
}

func TestHoldApproveAndDenyLifecycleRedactedAuthorOnlyViewAnd24hExpiry(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	other := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit", SharedView: "{" + chatID + "}", SharedEdit: "{" + chatID + "}"}
	r.setAccess(otherUser, other)
	if err := app.Say(ctx, r.store, ownerFull, chatID, "prepare the deck", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"Prepare Q4 deck"}`})
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	if row := r.runRow(job.Args.ReplyID); row.State != "waiting" {
		t.Fatalf("run = %+v", row)
	}
	var holdID string
	var holdTurnSeq int
	var blocked int
	if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &holdTurnSeq); err != nil || holdTurnSeq != 1 {
		t.Fatalf("hold = %s seq %d: %v", holdID, holdTurnSeq, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.turns WHERE chat_id = $1::uuid AND role = 'blocked'`, chatID).Scan(&blocked); err != nil || blocked != 1 {
		t.Fatalf("blocked rows = %d: %v", blocked, err)
	}
	ownerMux, otherMux := r.httpMux(ownerFull), r.httpMux(other)
	get := func(mux *http.ServeMux) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/chats/"+chatID, nil))
		return rec
	}
	ownerView, otherView := get(ownerMux), get(otherMux)
	if ownerView.Code != http.StatusOK || !strings.Contains(ownerView.Body.String(), `"tool_name":"open_task"`) || strings.Contains(ownerView.Body.String(), `"arguments"`) {
		t.Fatalf("author view = %d %s", ownerView.Code, ownerView.Body.String())
	}
	if otherView.Code != http.StatusOK || !strings.Contains(otherView.Body.String(), `"hold":null`) {
		t.Fatalf("other view = %d %s", otherView.Code, otherView.Body.String())
	}
	post := func(mux *http.ServeMux, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec
	}
	path := "/api/chats/" + chatID + "/holds/" + holdID + "/approve"
	if got := post(otherMux, path, `{}`); got.Code != http.StatusForbidden {
		t.Fatalf("other approve status = %d", got.Code)
	}
	if got := post(ownerMux, "/api/chats/"+chatID+"/holds/018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb/approve", `{}`); got.Code != http.StatusNotFound {
		t.Fatalf("missing hold status = %d", got.Code)
	}
	if err := app.Say(ctx, r.store, ownerFull, chatID, "another", app.Picks{}); !errors.Is(err, app.ErrBusy) {
		var holdState, holdReason string
		_ = r.owner.QueryRow(ctx, `SELECT state, reason FROM chat.holds WHERE id = $1::uuid`, holdID).Scan(&holdState, &holdReason)
		t.Fatalf("Say while waiting error = %v run=%+v hold=%s/%s", err, r.runRow(job.Args.ReplyID), holdState, holdReason)
	}
	if got := post(ownerMux, "/api/chats/"+chatID, `{"body":"another"}`); got.Code != http.StatusConflict {
		t.Fatalf("say while waiting status = %d body=%s", got.Code, got.Body.String())
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET created_at = now() - interval '3 hours' WHERE id = $1::uuid`, job.Args.ReplyID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.deltas SET at = now() - interval '3 hours' WHERE line_id = $1::uuid`, job.Args.ReplyID); err != nil {
		t.Fatal(err)
	}
	if n, err := r.store.Sweep(ctx); err != nil || n != 0 {
		t.Fatalf("sweep = %d: %v", n, err)
	}
	if row := r.runRow(job.Args.ReplyID); row.State != "waiting" {
		t.Fatalf("sweep changed run: %+v", row)
	}
	if got := post(ownerMux, path, `{"allow_for_chat":true}`); got.Code != http.StatusAccepted {
		t.Fatalf("approve status = %d %s", got.Code, got.Body.String())
	}
	var allowance int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.tool_allowances WHERE chat_id = $1::uuid AND user_id = $2::uuid AND tool = 'open_task'`, chatID, ownerUser).Scan(&allowance); err != nil || allowance != 1 {
		t.Fatalf("allowance = %d: %v", allowance, err)
	}
	if got := post(ownerMux, path, `{}`); got.Code != http.StatusConflict {
		t.Fatalf("second approve status = %d", got.Code)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if lines := r.lines(chatID); len(lines) != 2 || lines[1].Status != "done" {
		t.Fatalf("lines = %+v", lines)
	}
	expireChat := r.open()
	if err := app.Say(ctx, r.store, ownerFull, expireChat, "another task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c2", Name: "open_task", Args: `{"goal":"Expire me"}`})
	})
	expireJob := r.lastJob()
	if err := r.run(expireJob, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.holds SET created_at = now() - interval '25 hours' WHERE chat_id = $1::uuid AND state = 'pending'`, expireChat); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var state, reason string
	if err := r.owner.QueryRow(ctx, `SELECT state, reason FROM chat.holds WHERE chat_id = $1::uuid AND line_id = $2::uuid`, expireChat, expireJob.Args.ReplyID).Scan(&state, &reason); err != nil || state != "closed" || reason != "expired" {
		t.Fatalf("expired hold = %s/%s: %v", state, reason, err)
	}
	expiredWant := `tokens=2 input_tokens=1 output_tokens=1 cache_read=0 cache_write=0 reasoning=0 cost_micro_usd=null cost_usd=null price_source=null estimated=false context_window absent context_tokens=2`
	if got := detailOf(t, readLine(t, ownerMux, expireChat, expireJob.Args.ReplyID)); got != expiredWant {
		t.Errorf("expired line =\n%s\nwant\n%s", got, expiredWant)
	}
	revokedChat := r.open()
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, revokedChat, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	other.SharedView, other.SharedEdit = "{"+revokedChat+"}", "{"+revokedChat+"}"
	r.setAccess(otherUser, other)
	if err := app.Say(ctx, r.store, other, revokedChat, "author line", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "access", Name: "open_task", Args: `{"goal":"Author hold"}`})
	})
	revokedJob := r.lastJob()
	if err := r.run(revokedJob, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `INSERT INTO chat.deltas (chat_id, line_id, seq, kind, body) VALUES ($1::uuid, $2::uuid, 2, 'text', repeat('x', 40000))`, revokedChat, revokedJob.Args.ReplyID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `DELETE FROM identity.shares WHERE object_type = 'chat' AND object_id = $1::uuid AND user_id = $2::uuid`, revokedChat, otherUser); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, ownerFull, revokedChat, "continue", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.holds WHERE chat_id = $1::uuid AND line_id = $2::uuid`, revokedChat, revokedJob.Args.ReplyID).Scan(&state); err != nil || state != "closed" {
		t.Fatalf("revoked hold state = %s: %v", state, err)
	}
	if row := r.runRow(revokedJob.Args.ReplyID); row.State != "failed" || !row.HistoryNil {
		t.Fatalf("revoked author run = %+v", row)
	}
	var failClass string
	if err := r.owner.QueryRow(ctx, `SELECT attempts -> 0 ->> 'class' FROM chat.lines WHERE id = $1::uuid`, revokedJob.Args.ReplyID).Scan(&failClass); err != nil || failClass != "access" {
		t.Fatalf("revoked author failure class = %q: %v", failClass, err)
	}
	var failedBodyRunes int
	if err := r.owner.QueryRow(ctx, `SELECT char_length(body) FROM chat.lines WHERE id = $1::uuid`, revokedJob.Args.ReplyID).Scan(&failedBodyRunes); err != nil || failedBodyRunes != 40000 {
		t.Fatalf("revoked author failed body length = %d: %v", failedBodyRunes, err)
	}
	deniedChat := r.open()
	if err := app.Say(ctx, r.store, ownerFull, deniedChat, "deny this", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "d1", Name: "open_task", Args: `{"goal":"Must not run"}`})
	})
	deniedJob := r.lastJob()
	if err := r.run(deniedJob, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, deniedChat).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if got := post(ownerMux, "/api/chats/"+deniedChat+"/holds/"+holdID+"/deny", ""); got.Code != http.StatusAccepted {
		t.Fatalf("deny status = %d %s", got.Code, got.Body.String())
	}
	r.stub.reply(func(_ int, s *frames) { s.delta("denied"); s.done("m1", 1, 1, nil) })
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if got := r.stub.seen()[len(r.stub.seen())-1]; !containsToolResult(agentMessages(got), "d1", "open_task", "denied by user") {
		t.Fatalf("denied tool result absent: %+v", got.Messages)
	}
	var toolName, toolBody string
	var toolError bool
	if err := r.owner.QueryRow(ctx, `SELECT tool_name, body, is_error FROM chat.turns WHERE line_id = $1::uuid AND tool_id = 'd1' ORDER BY seq DESC LIMIT 1`, deniedJob.Args.ReplyID).Scan(&toolName, &toolBody, &toolError); err != nil || toolName != "open_task" || toolBody != "denied by user" || !toolError {
		t.Fatalf("denied turn = %s/%s/%v: %v", toolName, toolBody, toolError, err)
	}
}

func containsToolResult(messages []agentloop.Message, id, name, text string) bool {
	for _, message := range messages {
		if message.Role == agentloop.RoleTool && message.ToolID == id && message.ToolName == name && message.Text == text {
			return true
		}
	}
	return false
}

func TestApprovedCallRevalidationAndCrashRecoveryWithoutSecondDial(t *testing.T) {
	r, tools := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "prepare the deck", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "bad", Name: "open_task", Args: `{"goal":"Must not run"}`})
			return
		}
		s.delta("blocked")
		s.done("m1", 1, 1, nil)
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.holds SET calls[1] = jsonb_set(calls[1], '{args_digest}', '"tampered"'::jsonb) WHERE id = $1::uuid`, holdID); err != nil {
		t.Fatal(err)
	}
	if err := app.ApproveHold(ctx, r.store, ownerFull, chatID, holdID, false); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	seen := r.stub.seen()
	resumedMessages := agentMessages(seen[len(seen)-1])
	if !containsToolResult(resumedMessages, "bad", "open_task", "blocked: argument digest mismatch") {
		t.Fatalf("tampered call result = %+v", resumedMessages)
	}
	var actualName, actualBody string
	var actualError bool
	if err := r.owner.QueryRow(ctx, `SELECT tool_name, body, is_error FROM chat.turns WHERE line_id = $1::uuid AND tool_id = 'bad' ORDER BY seq DESC LIMIT 1`, job.Args.ReplyID).Scan(&actualName, &actualBody, &actualError); err != nil || actualName != "open_task" || actualBody != "blocked: argument digest mismatch" || !actualError {
		t.Fatalf("revalidation turn = %s/%s/%v: %v", actualName, actualBody, actualError, err)
	}
	var count int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal = 'Must not run'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("tampered task count = %d: %v", count, err)
	}

	crashChat := r.open()
	if err := app.Say(ctx, r.store, ownerFull, crashChat, "make both tasks", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	callStart := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		if call == callStart+1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"First task"}`}, stubTool{ID: "c2", Name: "open_task", Args: `{"goal":"Second task"}`})
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	crashJob := r.lastJob()
	if err := r.run(crashJob, 1); err != nil {
		t.Fatal(err)
	}
	var seq int
	var crashHoldID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, crashChat).Scan(&crashHoldID, &seq); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ApproveHold(ctx, ownerFull, crashChat, crashHoldID, false); err != nil {
		t.Fatal(err)
	}
	resumeJob := r.lastJob()
	claim, err := r.store.Claim(ctx, ownerFull, resumeJob.Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee")
	if err != nil || claim.DecidedHold == nil {
		t.Fatalf("resume claim = %+v: %v", claim, err)
	}
	scope := claim.Scope
	first, err := tools.OpenTask(ctx, ownerFull, scope, chat.NewTaskInput{Goal: "First task"})
	if err != nil {
		t.Fatal(err)
	}
	firstOutput, err := json.Marshal(map[string]string{"id": first.ID, "status": first.Status, "goal": "First task"})
	if err != nil {
		t.Fatal(err)
	}
	scopedID := agentloop.ScopedCallID(seq, "c1")
	log := r.store.ActionLog(scope)
	// The row a real dial writes: this tool with these arguments.
	digest := agentloop.CallDigest("open_task", agentloop.OpChange, json.RawMessage(`{"goal":"First task"}`))
	if err := log.BeginDial(ctx, agentloop.ActionRecord{CallID: scopedID, RunID: resumeJob.Args.ReplyID, ObjectID: crashChat, UserID: ownerUser, ToolName: "open_task", Action: "change open_task", Preview: "open_task()", ArgsDigest: digest}); err != nil {
		t.Fatal(err)
	}
	if err := log.FinishDial(ctx, resumeJob.Args.ReplyID, scopedID, agentloop.ActionStateDone, "cached", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SaveCachedToolOutput(ctx, scope, crashChat, resumeJob.Args.ReplyID, ownerUser, "open_task", scopedID, agentloop.ToolResult{Output: string(firstOutput)}); err != nil {
		t.Fatal(err)
	}
	if err := r.run(resumeJob, 2); err != nil {
		t.Fatal(err)
	}
	seen = r.stub.seen()
	resumedMessages = agentMessages(seen[len(seen)-1])
	if !containsToolResult(resumedMessages, "c1", "open_task", string(firstOutput)) {
		t.Fatalf("cached first result = %+v", resumedMessages)
	}
	if !hasToolMessage(resumedMessages, "c2", "open_task") {
		t.Fatalf("second tool result absent: %+v", resumedMessages)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal IN ('First task', 'Second task')`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("crash recovery tasks = %d: %v", count, err)
	}
}

func hasToolMessage(messages []agentloop.Message, id, name string) bool {
	for _, message := range messages {
		if message.Role == agentloop.RoleTool && message.ToolID == id && message.ToolName == name {
			return true
		}
	}
	return false
}

func agentMessages(call stubCall) []agentloop.Message {
	out := make([]agentloop.Message, 0, len(call.Messages))
	for _, message := range call.Messages {
		out = append(out, agentloop.Message{Role: agentloop.MessageRole(message.Role), Text: message.Text, ToolName: message.ToolName, ToolID: message.ToolID})
	}
	return out
}

func TestHoldAtRound14ResumesOnRound15AndNeverRunsRound16(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "go to the fourteenth round", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	start := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		round := call - start
		if round <= 13 {
			s.doneCalls("m1", 1, 0, nil, stubTool{ID: fmt.Sprintf("read%d", round), Name: "find_tool", Args: `{"query":"x"}`})
			return
		}
		if round == 14 {
			s.doneCalls("m1", 1, 0, nil, stubTool{ID: "held14", Name: "open_task", Args: `{"goal":"Round 14 task"}`})
			return
		}
		if round == 15 {
			s.doneCalls("m1", 1, 0, nil, stubTool{ID: "read15", Name: "find_tool", Args: `{"query":"x"}`})
			return
		}
		t.Fatalf("unexpected model call %d", round)
	})
	job := r.lastJob()
	for round := 1; round <= 14; round++ {
		if err := r.run(job, 1); err != nil {
			t.Fatal(err)
		}
		if round < 14 {
			job = r.lastJob()
		}
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ApproveHold(ctx, ownerFull, chatID, holdID, false); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if jobs := r.jobs(); len(jobs) != 15 || jobs[len(jobs)-1].Args.Round != 15 {
		t.Fatalf("round jobs = %+v", jobs)
	}
	lines := r.lines(chatID)
	if lines[len(lines)-1].Status != "failed" || reasonOf(lines[len(lines)-1]) != "the reply took too many steps" {
		t.Fatalf("round 15 line = %+v", lines[len(lines)-1])
	}

	chat2 := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chat2, "hold on round fifteen", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	start = len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		round := call - start
		if round <= 14 {
			s.doneCalls("m1", 1, 0, nil, stubTool{ID: fmt.Sprintf("r%d", round), Name: "find_tool", Args: `{"query":"x"}`})
			return
		}
		if round == 15 {
			s.doneCalls("m1", 1, 0, nil, stubTool{ID: "held15", Name: "open_task", Args: `{"goal":"Must not pause"}`})
			return
		}
		t.Fatalf("unexpected model call %d", round)
	})
	job = r.lastJob()
	for round := 1; round <= 15; round++ {
		if err := r.run(job, 1); err != nil {
			t.Fatal(err)
		}
		if round < 15 {
			job = r.lastJob()
		}
	}
	var count int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid`, chat2).Scan(&count); err != nil || count != 0 {
		t.Fatalf("round 15 holds = %d: %v", count, err)
	}
	if row := r.runRow(job.Args.ReplyID); row.State != "failed" || !row.HistoryNil {
		t.Fatalf("round 15 hold run = %+v", row)
	}
	if len(r.jobs()) != 30 {
		t.Fatalf("round 15 hold added a job: %d", len(r.jobs()))
	}
}

func TestSharedChatReplyRunsAsAuthorStripsPersonalMemoryAndIsolatesHolds(t *testing.T) {
	r, tools := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()

	// Seed private Task A owned by ownerUser and private Task B owned by otherUser.
	ownerTaskAccess := tasks.Access{UserID: ownerUser, Allow: "task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	otherTaskAccess := tasks.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	if _, err := tasks.OpenTask(ctx, tools.tasks, nil, ownerTaskAccess, tasks.Opening{Goal: "Owner secret task"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.OpenTask(ctx, tools.tasks, nil, otherTaskAccess, tasks.Opening{Goal: "Editor private task"}); err != nil {
		t.Fatal(err)
	}

	// Owner opens a chat and shares it with otherUser as editor.
	ownerFull := chat.Access{
		UserID: ownerUser,
		Allow:  "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,automation:create,automation:view,automation:edit,agent:view",
		Teams:  "{" + toolsTeamA + "}",
	}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}

	editorFull := chat.Access{
		UserID:     otherUser,
		Allow:      "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,automation:create,automation:view,automation:edit,agent:view",
		Teams:      "{" + toolsTeamA + "}",
		SharedView: "{" + chatID + "}",
		SharedEdit: "{" + chatID + "}",
	}
	r.setAccess(otherUser, editorFull)

	// User B (editor) sends a message in User A's shared chat.
	if err := app.Say(ctx, r.store, editorFull, chatID, "list my tasks then automate", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	job1 := r.lastJob()

	// Verify chat.runs.author_id = otherUser.
	var runAuthor string
	if err := r.owner.QueryRow(ctx, `SELECT author_id::text FROM chat.runs WHERE id = $1::uuid`, job1.Args.ReplyID).Scan(&runAuthor); err != nil {
		t.Fatal(err)
	}
	if runAuthor != otherUser {
		t.Fatalf("run author_id = %s, want %s", runAuthor, otherUser)
	}

	start := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		round := call - start
		if round == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "lt1", Name: "list_tasks", Args: `{"limit":20}`})
			return
		}
		if round == 2 {
			s.doneCalls("m1", 1, 1, nil, stubTool{
				ID:   "ca1",
				Name: "create_automation",
				Args: `{"goal":"Weekly summary","name":"Weekly summary","agent_id":"","kind":"cron","spec":"0 9 * * 1","budget_cents":500}`,
			})
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})

	if err := r.run(job1, 1); err != nil {
		t.Fatal(err)
	}
	job2 := r.lastJob()
	if err := r.run(job2, 1); err != nil {
		t.Fatal(err)
	}

	calls := r.stub.seen()[start:]
	if len(calls) != 2 {
		t.Fatalf("gateway calls = %d, want 2", len(calls))
	}
	// Personal memory tools must be absent in a shared chat.
	for _, tool := range calls[0].Tools {
		if tool.Name == "search_memory" || tool.Name == "save_memory" {
			t.Fatalf("personal memory tool %q offered in shared chat", tool.Name)
		}
	}
	// list_tasks must return only User B's task and never User A's private task.
	var tasksOut []chat.TaskItem
	for _, msg := range calls[1].Messages {
		if msg.Role == "tool" && msg.ToolName == "list_tasks" {
			if err := json.Unmarshal([]byte(msg.Text), &tasksOut); err != nil {
				t.Fatalf("list_tasks output = %q (%v)", msg.Text, err)
			}
		}
	}
	if len(tasksOut) != 1 || tasksOut[0].Title != "Editor private task" {
		t.Fatalf("list_tasks = %+v, want only Editor private task", tasksOut)
	}

	// Round 2 held on create_automation: only author_id (otherUser) sees hold preview and can decide it.
	ownerView, err := app.Read(ctx, r.store, ownerFull, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if ownerView.Hold != nil {
		t.Fatalf("owner saw editor hold = %+v, want nil", ownerView.Hold)
	}
	editorView, err := app.Read(ctx, r.store, editorFull, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if editorView.Hold == nil || editorView.Hold.ID == "" {
		t.Fatalf("editor hold = %+v, want pending hold", editorView.Hold)
	}
	holdID := editorView.Hold.ID
	if err := app.ApproveHold(ctx, r.store, ownerFull, chatID, holdID, false); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("owner ApproveHold = %v, want ErrAccess", err)
	}
	if err := app.DenyHold(ctx, r.store, ownerFull, chatID, holdID); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("owner DenyHold = %v, want ErrAccess", err)
	}
	if err := app.DenyHold(ctx, r.store, editorFull, chatID, holdID); err != nil {
		t.Fatalf("editor DenyHold = %v", err)
	}
}

// A bad open_task goal is blocked by the policy: never held, even with no allowance.
func TestOpenTaskBadGoalBlockedNotHeld(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "open a task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "badgoal", Name: "open_task", Args: `{"goal":"a","Goal":"b"}`})
			return
		}
		s.delta("blocked")
		s.done("m1", 1, 1, nil)
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	// The round with the blocked call ends; the next round writes the reply.
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var holds int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid`, chatID).Scan(&holds); err != nil || holds != 0 {
		t.Fatalf("holds = %d: %v, want 0", holds, err)
	}
	var body, state string
	var isError bool
	if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'badgoal' ORDER BY seq DESC LIMIT 1`, job.Args.ReplyID).Scan(&body, &isError); err != nil || body != "blocked: invalid arguments" || !isError {
		t.Fatalf("tool message = %q error=%v: %v", body, isError, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.runs WHERE id = $1::uuid`, job.Args.ReplyID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("reply state = %q: %v, want done", state, err)
	}
}

// An ordinary call whose log row is still dialing never runs its handler again.
func TestOrdinaryDialingCallNeverRunsAgain(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	crashChat := r.open()
	if err := app.Say(ctx, r.store, ownerFull, crashChat, "make the task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"First task"}`})
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	crashJob := r.lastJob()
	if err := r.run(crashJob, 1); err != nil {
		t.Fatal(err)
	}
	var seq int
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, crashChat).Scan(&holdID, &seq); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ApproveHold(ctx, ownerFull, crashChat, holdID, false); err != nil {
		t.Fatal(err)
	}
	resumeJob := r.lastJob()
	claim, err := r.store.Claim(ctx, ownerFull, resumeJob.Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee")
	if err != nil || claim.DecidedHold == nil {
		t.Fatalf("resume claim = %+v: %v", claim, err)
	}
	scopedID := agentloop.ScopedCallID(seq, "c1")
	digest := agentloop.CallDigest("open_task", agentloop.OpChange, json.RawMessage(`{"goal":"First task"}`))
	if err := r.store.ActionLog(claim.Scope).BeginDial(ctx, agentloop.ActionRecord{CallID: scopedID, RunID: resumeJob.Args.ReplyID, ObjectID: crashChat, UserID: ownerUser, ToolName: "open_task", Action: "change open_task", Preview: "open_task()", ArgsDigest: digest}); err != nil {
		t.Fatal(err)
	}
	if err := r.run(resumeJob, 2); err != nil {
		t.Fatal(err)
	}
	var body, logState string
	var isError bool
	if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'c1' ORDER BY seq DESC LIMIT 1`, resumeJob.Args.ReplyID).Scan(&body, &isError); err != nil ||
		body != "agentloop: action already dialing or done: state=dialing" || !isError {
		t.Fatalf("c1 tool message = %q error=%v: %v", body, isError, err)
	}
	var count int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal = 'First task'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("tasks = %d: %v, want 0", count, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, resumeJob.Args.ReplyID, scopedID).Scan(&logState); err != nil || logState != "dialing" {
		t.Fatalf("log state = %q: %v, want dialing", logState, err)
	}
}

// A done row of another call under the same scoped call id, with a saved
// output, never answers an ordinary approved call.
func TestOrdinaryCallNeverTakesForeignSavedOutput(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	// Each case is its own chat of two model calls: open_task, then text.
	r.stub.reply(func(call int, s *frames) {
		if call%2 == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"First task"}`})
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	// Another tool's row, and the same tool's row for other arguments.
	for _, foreign := range []struct{ tool, digest string }{{"save_memory", "foreign"}, {"open_task", "wrong digest"}} {
		chatID := r.open()
		if err := app.Say(ctx, r.store, ownerFull, chatID, "make the task", app.Picks{}); err != nil {
			t.Fatal(err)
		}
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
		var seq int
		var holdID string
		if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &seq); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ApproveHold(ctx, ownerFull, chatID, holdID, false); err != nil {
			t.Fatal(err)
		}
		resumeJob := r.lastJob()
		replyID := resumeJob.Args.ReplyID
		claim, err := r.store.Claim(ctx, ownerFull, resumeJob.Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee")
		if err != nil || claim.DecidedHold == nil {
			t.Fatalf("resume claim = %+v: %v", claim, err)
		}
		scopedID := agentloop.ScopedCallID(seq, "c1")
		log := r.store.ActionLog(claim.Scope)
		if err := log.BeginDial(ctx, agentloop.ActionRecord{CallID: scopedID, RunID: replyID, ObjectID: chatID, UserID: ownerUser, ToolName: foreign.tool, Action: "change " + foreign.tool, Preview: foreign.tool + "()", ArgsDigest: foreign.digest}); err != nil {
			t.Fatal(err)
		}
		if err := r.store.SaveCachedToolOutput(ctx, claim.Scope, chatID, replyID, ownerUser, foreign.tool, scopedID, agentloop.ToolResult{Output: "foreign output"}); err != nil {
			t.Fatal(err)
		}
		if err := log.FinishDial(ctx, replyID, scopedID, agentloop.ActionStateDone, "", "", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if err := r.run(resumeJob, 2); err != nil {
			t.Fatal(err)
		}
		var body string
		var isError bool
		if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'c1' ORDER BY seq DESC LIMIT 1`, replyID).Scan(&body, &isError); err != nil ||
			body != "agentloop: action already dialing or done: state=done" || !isError {
			t.Fatalf("%s: c1 tool message = %q error=%v: %v", foreign.tool, body, isError, err)
		}
		var count int
		if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal = 'First task'`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s: tasks = %d: %v, want 0", foreign.tool, count, err)
		}
	}
}

// TestStartTaskRescuedPastTimeoutResolvesApprovedCall runs the worker entry
// point the way River rescues a crashed resume: attempt 2, after the reply's
// ten minutes. The approved call is still resolved, once, and the reply then
// ends as timed out without another model round.
func TestStartTaskRescuedPastTimeoutResolvesApprovedCall(t *testing.T) {
	r, tools := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,agent:create,agent:view,agent:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	agent := r.agent(ownerAccess, agents.AgentFields{Name: "Runner", Enabled: true})
	r.stub.reply(func(call int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "start_task", Args: `{"goal":"Start the run"}`})
	})
	for _, committed := range []bool{false, true} {
		chatID := r.open()
		if err := app.Say(ctx, r.store, ownerFull, chatID, "start it", app.Picks{AgentID: agent.ID}); err != nil {
			t.Fatal(err)
		}
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
		var holdID, digest string
		var seq int
		if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq, calls[1]->>'args_digest' FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &seq, &digest); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ApproveHold(ctx, ownerFull, chatID, holdID, false); err != nil {
			t.Fatal(err)
		}
		// Attempt 1 claims the round, begins the dial and dies.
		resumeJob := r.lastJob()
		replyID := resumeJob.Args.ReplyID
		claim, err := r.store.Claim(ctx, ownerFull, resumeJob.Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee")
		if err != nil || claim.DecidedHold == nil {
			t.Fatalf("resume claim = %+v: %v", claim, err)
		}
		scopedID := agentloop.ScopedCallID(seq, "c1")
		key := agentloop.DeriveIdempotencyKey(replyID, scopedID)
		if err := r.store.ActionLog(claim.Scope).BeginDial(ctx, agentloop.ActionRecord{CallID: scopedID, RunID: replyID, ObjectID: chatID, UserID: ownerUser, ToolName: "start_task", Action: "start", Preview: "start", ArgsDigest: digest}); err != nil {
			t.Fatal(err)
		}
		if committed {
			if _, err := tools.StartTask(ctx, ownerFull, claim.Scope, chat.StartTaskInput{Goal: "Start the run", AgentID: agent.ID, OpenKey: key}); err != nil {
				t.Fatal(err)
			}
		}
		// River rescues it after RescueStuckAfter, past the reply's Timeout.
		if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET created_at = now() - interval '16 minutes' WHERE id = $1::uuid`, replyID); err != nil {
			t.Fatal(err)
		}
		calls := len(r.stub.seen())
		if err := r.run(resumeJob, 2); err != nil {
			t.Fatal(err)
		}
		var taskID, body, logState, runState string
		var isError bool
		var keyed int
		if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'c1' ORDER BY seq DESC LIMIT 1`, replyID).Scan(&body, &isError); err != nil {
			t.Fatalf("committed=%v: tool message: %v", committed, err)
		}
		if err := r.owner.QueryRow(ctx, `SELECT count(*), COALESCE(min(id::text), '') FROM tasks.tasks WHERE open_key = $1::uuid`, key).Scan(&keyed, &taskID); err != nil || keyed != 1 {
			t.Fatalf("committed=%v: tasks for key = %d: %v, want 1 (tool message %q)", committed, keyed, err, body)
		}
		want := `{"id":"` + taskID + `","status":"Planning","goal":"Start the run","agent_id":"` + agent.ID + `","budget":2000000}`
		if body != want || isError {
			t.Fatalf("committed=%v: tool message = %q error=%v, want %q", committed, body, isError, want)
		}
		if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, replyID, scopedID).Scan(&logState); err != nil || logState != "done" {
			t.Fatalf("committed=%v: log state = %q: %v, want done", committed, logState, err)
		}
		if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.runs WHERE id = $1::uuid`, replyID).Scan(&runState); err != nil || runState != "failed" {
			t.Fatalf("committed=%v: run state = %q: %v, want failed", committed, runState, err)
		}
		if got := len(r.stub.seen()); got != calls {
			t.Fatalf("committed=%v: model calls = %d, want %d", committed, got, calls)
		}
	}
	var total int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE goal = 'Start the run'`).Scan(&total); err != nil || total != 2 {
		t.Fatalf("tasks = %d: %v, want 2", total, err)
	}
}

// countingTools counts the start_task handler runs and calls after once the
// task is open, before the call's outcome is written.
type countingTools struct {
	rigActionTools
	starts *atomic.Int32
	after  func()
}

func (t countingTools) StartTask(ctx context.Context, access chat.Access, scope chat.AccessScope, in chat.StartTaskInput) (chat.StartedTask, error) {
	t.starts.Add(1)
	res, err := t.rigActionTools.StartTask(ctx, access, scope, in)
	if t.after != nil {
		t.after()
	}
	return res, err
}

// startTaskRig is a tools rig whose start_task handler is counted, with an
// agent and a model that always asks for one start_task call.
func startTaskRig(t *testing.T) (*rig, *countingTools, chat.Access, string) {
	t.Helper()
	r, tools := newToolsRig(t)
	seedToolsIdentity(t, r)
	access := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,agent:create,agent:view,agent:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, access)
	agent := r.agent(ownerAccess, agents.AgentFields{Name: "Runner", Enabled: true})
	r.stub.reply(func(call int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "start_task", Args: `{"goal":"Start the run"}`})
	})
	counting := &countingTools{rigActionTools: tools, starts: &atomic.Int32{}}
	r.deps.Tools = counting
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
	return r, counting, access, agent.ID
}

// approvedStartTask opens a chat whose reply holds one start_task call, approves
// it, and returns the resume job, the call's scoped id and its open key.
func approvedStartTask(t *testing.T, r *rig, access chat.Access, agentID string) (string, job, string, string) {
	t.Helper()
	ctx := context.Background()
	chatID := r.open()
	if err := app.Say(ctx, r.store, access, chatID, "start it", app.Picks{AgentID: agentID}); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var holdID string
	var seq int
	if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &seq); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ApproveHold(ctx, access, chatID, holdID, false); err != nil {
		t.Fatal(err)
	}
	resume := r.lastJob()
	scopedID := agentloop.ScopedCallID(seq, "c1")
	return chatID, resume, scopedID, agentloop.DeriveIdempotencyKey(resume.Args.ReplyID, scopedID)
}

// crashBeforeCommit is attempt 1 of a resume that claims the round, begins
// the dial and dies before the task commits.
func crashBeforeCommit(t *testing.T, r *rig, access chat.Access, chatID string, resume job, scopedID string) {
	t.Helper()
	ctx := context.Background()
	claim, err := r.store.Claim(ctx, access, resume.Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee")
	if err != nil || claim.DecidedHold == nil {
		t.Fatalf("resume claim = %+v: %v", claim, err)
	}
	digest := claim.DecidedHold.Calls[0].ArgsDigest
	if err := r.store.ActionLog(claim.Scope).BeginDial(ctx, agentloop.ActionRecord{CallID: scopedID, RunID: resume.Args.ReplyID, ObjectID: chatID, UserID: ownerUser, ToolName: "start_task", Action: "start", Preview: "start", ArgsDigest: digest}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) text(query string, args ...any) string {
	r.t.Helper()
	var out string
	if err := r.owner.QueryRow(context.Background(), query, args...).Scan(&out); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return out
}

func (r *rig) toolMessage(replyID string) string {
	r.t.Helper()
	// The first answer of c1; a later round's c1 is held again.
	return r.text(`SELECT body || ' error=' || is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'c1' AND body <> 'awaiting approval' ORDER BY seq LIMIT 1`, replyID)
}

// Stale cleanup leaves a reply whose approved start_task call is not yet
// resolved to River's rescue, until RecoverFor and a minute; after that it
// fails it and a late rescue resolves nothing.
func TestStaleCleanupKeepsApprovedStartTaskForRescue(t *testing.T) {
	r, tools, access, agentID := startTaskRig(t)
	ctx := context.Background()
	age := func(replyID, by string) {
		if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET created_at = now() - $2::interval WHERE id = $1::uuid`, replyID, by); err != nil {
			t.Fatal(err)
		}
	}

	chatID, resume, scopedID, key := approvedStartTask(t, r, access, agentID)
	replyID := resume.Args.ReplyID
	crashBeforeCommit(t, r, access, chatID, resume, scopedID)
	age(replyID, "11 minutes")
	if err := app.Say(ctx, r.store, access, chatID, "are you there", app.Picks{AgentID: agentID}); !errors.Is(err, app.ErrBusy) {
		t.Fatalf("say at 11 minutes = %v, want app.ErrBusy", err)
	}
	if got := r.text(`SELECT state FROM chat.runs WHERE id = $1::uuid`, replyID); got != "running" {
		t.Fatalf("run after cleanup = %s, want running", got)
	}
	age(replyID, "16 minutes")
	if err := r.run(resume, 2); err != nil {
		t.Fatal(err)
	}
	taskID := r.text(`SELECT COALESCE(min(id::text), '') || ' ' || count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key)
	id, _, _ := strings.Cut(taskID, " ")
	if !strings.HasSuffix(taskID, " 1") || tools.starts.Load() != 1 {
		t.Fatalf("tasks for key = %q, handler runs = %d, want 1 and 1", taskID, tools.starts.Load())
	}
	want := `{"id":"` + id + `","status":"Planning","goal":"Start the run","agent_id":"` + agentID + `","budget":2000000} error=false`
	if got := r.toolMessage(replyID); got != want {
		t.Fatalf("tool message = %q, want %q", got, want)
	}
	if got := r.text(`SELECT state FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, replyID, scopedID); got != "done" {
		t.Fatalf("log state = %s, want done", got)
	}
	if got := r.text(`SELECT state FROM chat.runs WHERE id = $1::uuid`, replyID); got != "failed" {
		t.Fatalf("run state = %s, want failed", got)
	}

	// A rescue past RecoverFor resolves nothing and ends the reply as timed out.
	past, pastResume, pastScoped, pastKey := approvedStartTask(t, r, access, agentID)
	crashBeforeCommit(t, r, access, past, pastResume, pastScoped)
	age(pastResume.Args.ReplyID, "25 minutes 30 seconds")
	if err := r.run(pastResume, 2); err != nil {
		t.Fatal(err)
	}
	if got := r.text(`SELECT state || ' ' || (SELECT count(*) FROM tasks.tasks WHERE open_key = $2::uuid) FROM chat.runs WHERE id = $1::uuid`, pastResume.Args.ReplyID, pastKey); got != "failed 0" || tools.starts.Load() != 1 {
		t.Fatalf("rescue past RecoverFor: run and tasks = %s, handler runs = %d, want failed 0 and 1", got, tools.starts.Load())
	}

	// Past RecoverFor and the minute: cleanup fails it, the rescue does nothing.
	late, lateResume, lateScoped, lateKey := approvedStartTask(t, r, access, agentID)
	crashBeforeCommit(t, r, access, late, lateResume, lateScoped)
	age(lateResume.Args.ReplyID, "27 minutes")
	if err := app.Say(ctx, r.store, access, late, "are you there", app.Picks{AgentID: agentID}); err != nil {
		t.Fatalf("say at 27 minutes = %v, want nil", err)
	}
	if err := r.run(lateResume, 2); err != nil {
		t.Fatal(err)
	}
	if got := r.text(`SELECT state || ' ' || (SELECT count(*) FROM tasks.tasks WHERE open_key = $2::uuid) FROM chat.runs WHERE id = $1::uuid`, lateResume.Args.ReplyID, lateKey); got != "failed 0" || tools.starts.Load() != 1 {
		t.Fatalf("late run and tasks = %s, handler runs = %d, want failed 0 and 1", got, tools.starts.Load())
	}
}

// heldAttempt runs attempt 1 of resume while, once the task is open, another
// transaction holds the locks of lockSQL until the attempt returns. It
// returns how long the attempt took and its error.
func heldAttempt(t *testing.T, r *rig, tools *countingTools, resume job, limit time.Duration, lockSQL ...string) (time.Duration, error) {
	t.Helper()
	ctx := context.Background()
	var lock pgx.Tx
	tools.after = func() {
		var err error
		if lock, err = r.owner.Begin(ctx); err != nil {
			t.Error(err)
			return
		}
		for _, q := range lockSQL {
			if _, err := lock.Exec(ctx, q); err != nil {
				t.Error(err)
			}
		}
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- r.run(resume, 1) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(limit + 10*time.Second):
		t.Errorf("attempt still waiting on the lock after %v", time.Since(start))
		if lock != nil {
			_ = lock.Rollback(ctx)
		}
		err = <-done
	}
	elapsed := time.Since(start)
	tools.after = nil
	if lock != nil {
		_ = lock.Rollback(ctx)
	}
	return elapsed, err
}

// failedOnce checks that the reply failed with one task for key and one
// handler run, and that a second attempt opens no task and runs no handler.
func failedOnce(t *testing.T, r *rig, tools *countingTools, resume job, key string) {
	t.Helper()
	check := func(when string) {
		t.Helper()
		got := r.text(`SELECT (SELECT state FROM chat.runs WHERE id = $1::uuid) || ' ' || (SELECT count(*) FROM tasks.tasks WHERE open_key = $2::uuid)`, resume.Args.ReplyID, key)
		if got != "failed 1" || tools.starts.Load() != 1 {
			t.Fatalf("%s: run and tasks for key = %s, handler runs = %d, want failed 1 and 1", when, got, tools.starts.Load())
		}
	}
	check("after attempt 1")
	if err := r.run(resume, 2); err != nil {
		t.Fatalf("attempt 2 = %v, want nil", err)
	}
	check("after attempt 2")
}

// A recovery whose detached write waits on a held row lock ends within
// DialWriteTimeout and fails the reply; the call is never run again.
func TestRecoveryUnderLockEndsWithinDialWriteTimeout(t *testing.T) {
	r, tools, access, agentID := startTaskRig(t)
	chatID, resume, scopedID, key := approvedStartTask(t, r, access, agentID)
	replyID := resume.Args.ReplyID
	crashBeforeCommit(t, r, access, chatID, resume, scopedID)
	elapsed, err := heldAttempt(t, r, tools, resume, app.DialWriteTimeout,
		`SELECT 1 FROM chat.action_logs WHERE scope_id = '`+replyID+`'::uuid AND call_id = '`+scopedID+`' FOR UPDATE`)
	if err != nil || elapsed > app.DialWriteTimeout+5*time.Second {
		t.Fatalf("attempt under the lock = %v after %v, want nil within %v", err, elapsed, app.DialWriteTimeout+5*time.Second)
	}
	failedOnce(t, r, tools, resume, key)
}

// A start_task call whose output could not be saved fails the reply and
// never runs its handler again.
func TestFailedStartTaskWithoutOutputNeverRunsAgain(t *testing.T) {
	r, tools, access, agentID := startTaskRig(t)
	_, resume, scopedID, key := approvedStartTask(t, r, access, agentID)
	replyID := resume.Args.ReplyID
	elapsed, err := heldAttempt(t, r, tools, resume, app.DialWriteTimeout, `LOCK TABLE chat.findings IN SHARE MODE`)
	if err != nil || elapsed > app.DialWriteTimeout+5*time.Second {
		t.Fatalf("attempt with the save held = %v after %v, want nil within %v", err, elapsed, app.DialWriteTimeout+5*time.Second)
	}
	state := r.text(`SELECT state || ' ' || (SELECT count(*) FROM chat.findings WHERE line_id = $1::uuid AND source_ref = $2) || ' ' || (SELECT count(*) FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND body <> 'awaiting approval') FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, replyID, scopedID)
	if state != "failed 0 0" {
		t.Fatalf("log, saved outputs, tool messages = %s, want failed 0 0", state)
	}
	failedOnce(t, r, tools, resume, key)
}

// A rescued job that finds a failed start_task row without output, while the
// run is still running, answers the duplicate error and never runs the handler.
func TestRescuedFailedStartTaskRowNeverRunsHandler(t *testing.T) {
	r, tools, access, agentID := startTaskRig(t)
	chatID, resume, scopedID, _ := approvedStartTask(t, r, access, agentID)
	crashBeforeCommit(t, r, access, chatID, resume, scopedID)
	if _, err := r.owner.Exec(context.Background(), `UPDATE chat.action_logs SET state = 'failed', completed_at = now() WHERE scope_id = $1::uuid AND call_id = $2`, resume.Args.ReplyID, scopedID); err != nil {
		t.Fatal(err)
	}
	if err := r.run(resume, 2); err != nil {
		t.Fatalf("rescue attempt = %v, want nil", err)
	}
	if got := tools.starts.Load(); got != 0 {
		t.Fatalf("handler runs = %d, want 0 from a failed row", got)
	}
}

// When both the saved output and the log row's state time out after the task
// commits, the reply fails with one task and one handler run in all.
func TestBothDialWritesTimeOutOpenOneTask(t *testing.T) {
	r, tools, access, agentID := startTaskRig(t)
	_, resume, scopedID, key := approvedStartTask(t, r, access, agentID)
	replyID := resume.Args.ReplyID
	limit := 2 * app.DialWriteTimeout
	elapsed, err := heldAttempt(t, r, tools, resume, limit,
		`LOCK TABLE chat.findings IN SHARE MODE`,
		`SELECT 1 FROM chat.action_logs WHERE scope_id = '`+replyID+`'::uuid AND call_id = '`+scopedID+`' FOR UPDATE`)
	if err != nil || elapsed > limit+5*time.Second {
		t.Fatalf("attempt with both writes held = %v after %v, want nil within %v", err, elapsed, limit+5*time.Second)
	}
	state := r.text(`SELECT state || ' ' || (SELECT count(*) FROM chat.findings WHERE line_id = $1::uuid AND source_ref = $2) FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, replyID, scopedID)
	if state != "dialing 0" {
		t.Fatalf("log, saved outputs = %s, want dialing 0", state)
	}
	failedOnce(t, r, tools, resume, key)
}

// An approved hold of someone other than the run's author does not keep the
// run from stale cleanup.
func TestStaleCleanupIgnoresAnotherEditorsHold(t *testing.T) {
	r, _, access, agentID := startTaskRig(t)
	ctx := context.Background()
	chatID := r.open()
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, access, chatID, "start it", app.Picks{AgentID: agentID}); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var replyID string
	if err := r.owner.QueryRow(ctx, `
		UPDATE chat.holds SET user_id = $2::uuid WHERE chat_id = $1::uuid AND state = 'pending'
		RETURNING line_id::text`, chatID, otherUser).Scan(&replyID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.holds SET state = 'approved', decided_at = now() WHERE chat_id = $1::uuid AND state = 'pending'`, chatID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET state = 'running', created_at = now() - interval '11 minutes' WHERE id = $1::uuid`, replyID); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, access, chatID, "are you there", app.Picks{AgentID: agentID}); err != nil {
		t.Fatalf("say at 11 minutes = %v, want nil", err)
	}
	if got := r.text(`SELECT state FROM chat.runs WHERE id = $1::uuid`, replyID); got != "failed" {
		t.Fatalf("run after cleanup = %s, want failed", got)
	}
}

// chat.run_recovering answers false to a caller who cannot view the chat,
// even when the run has an approved start_task call not yet resolved.
func TestRunRecoveringHidesOtherChatsAppRole(t *testing.T) {
	r, _, access, agentID := startTaskRig(t)
	ctx := context.Background()
	chatID, resume, scopedID, _ := approvedStartTask(t, r, access, agentID)
	crashBeforeCommit(t, r, access, chatID, resume, scopedID)
	recovering := func(who chat.Access) bool {
		t.Helper()
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var out bool
		if err := tx.QueryRow(ctx, `
			SELECT set_config('upmo.user_id', $1, true) IS NOT NULL AND set_config('upmo.allow', $2, true) IS NOT NULL
			   AND set_config('upmo.teams', '{}', true) IS NOT NULL AND set_config('upmo.shared_view', '{}', true) IS NOT NULL
			   AND set_config('upmo.shared_edit', '{}', true) IS NOT NULL`, who.UserID, who.Allow).Scan(&out); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(ctx, `SELECT chat.run_recovering($1::uuid)`, resume.Args.ReplyID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if !recovering(access) {
		t.Fatal("run_recovering for the author = false, want true")
	}
	if recovering(otherAccess) {
		t.Fatal("run_recovering for a caller without chat access = true, want false")
	}
}

// A NUL in a call's arguments is answered, stored as {}, never run or held;
// the escaped text \\u0000 is not a NUL and is held unchanged.
func TestNulToolArgumentsAnsweredNotStored(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "open tasks", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		s.doneCalls("m1", 1, 1, nil,
			stubTool{ID: "n1", Name: "open_task", Args: `{"goal":"a\u0000b"}`},
			stubTool{ID: "n2", Name: "start_task", Args: `{"goal":"a\u0000b"}`},
			stubTool{ID: "lit", Name: "open_task", Args: `{"goal":"a\\u0000b"}`},
		)
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := r.owner.QueryRow(ctx, `SELECT tool_calls FROM chat.turns WHERE line_id = $1::uuid AND role = 'assistant' ORDER BY seq LIMIT 1`, job.Args.ReplyID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored []agentloop.ToolCall
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 3 || string(stored[0].Arguments) != `{}` || string(stored[1].Arguments) != `{}` || stored[2].ID != "lit" {
		t.Fatalf("stored calls = %s", raw)
	}
	var litGoal string
	if err := json.Unmarshal(stored[2].Arguments, &struct{ Goal *string }{&litGoal}); err != nil || litGoal != `a\u0000b` {
		t.Fatalf("stored literal goal = %q: %v", litGoal, err)
	}
	for _, id := range []string{"n1", "n2"} {
		var body string
		var isError bool
		if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = $2`, job.Args.ReplyID, id).Scan(&body, &isError); err != nil || body != "invalid arguments: NUL character" || !isError {
			t.Fatalf("%s tool message = %q error=%v: %v", id, body, isError, err)
		}
	}
	var calls int
	var heldID, heldGoal string
	if err := r.owner.QueryRow(ctx, `SELECT cardinality(calls), calls[1]->>'call_id', calls[1]->'arguments'->>'goal' FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&calls, &heldID, &heldGoal); err != nil || calls != 1 || heldID != "lit" || heldGoal != `a\u0000b` {
		t.Fatalf("hold = %d calls %q %q: %v, want 1 lit", calls, heldID, heldGoal, err)
	}
	var tasks int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks`).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("tasks = %d: %v, want 0", tasks, err)
	}
}

// Missing and duplicate call ids are rewritten and blocked; the first id keeps
// its call and the next prompt matches each tool message to one distinct id.
func TestHeldCallIdsDistinctAndPresent(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	if err := app.Say(ctx, r.store, ownerFull, chatID, "open twins", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	start := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) {
		if call == start+1 {
			s.doneCalls("m1", 1, 1, nil,
				stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"Twin goal"}`},
				stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"Second twin"}`},
				stubTool{ID: "", Name: "open_task", Args: `{"goal":"No id"}`},
			)
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var holdID, heldID string
	var calls, seq int
	if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq, cardinality(calls), calls[1]->>'call_id' FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &seq, &calls, &heldID); err != nil || calls != 1 || heldID != "c1" {
		t.Fatalf("hold = %d calls %q: %v, want 1 c1", calls, heldID, err)
	}
	if err := r.store.ApproveHold(ctx, ownerFull, chatID, holdID, false); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	seen := r.stub.seen()
	if len(seen) != start+2 {
		t.Fatalf("model calls = %d, want %d", len(seen), start+2)
	}
	var ids []string
	tools := map[string]string{}
	for _, m := range seen[start+1].Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			for _, c := range m.ToolCalls {
				ids = append(ids, c.ID)
			}
		}
		if m.Role == "tool" {
			if _, dup := tools[m.ToolID]; dup {
				t.Fatalf("two tool messages for %q", m.ToolID)
			}
			tools[m.ToolID] = m.Text
		}
	}
	// The hold's seq is the round's first row, one past the run's seq.
	missing, dup := fmt.Sprintf("rejected_%d_2", seq-1), fmt.Sprintf("rejected_%d_1", seq-1)
	if want := []string{"c1", dup, missing}; !slices.Equal(ids, want) || len(tools) != 3 {
		t.Fatalf("prompt call ids = %q tool messages = %q, want %q", ids, tools, want)
	}
	if !strings.HasPrefix(tools["c1"], `{"id":"`) || tools[dup] != "blocked: duplicate_call_id" || tools[missing] != "blocked: missing_call_id" {
		t.Fatalf("tool messages = %q", tools)
	}
	var twins, blocked int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE goal = 'Twin goal'), count(*) FROM tasks.tasks`).Scan(&twins, &calls); err != nil || twins != 1 || calls != 1 {
		t.Fatalf("tasks = %d twin of %d: %v, want 1 of 1", twins, calls, err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.turns WHERE chat_id = $1::uuid AND role = 'blocked' AND body IN ('duplicate_call_id', 'missing_call_id')`, chatID).Scan(&blocked); err != nil || blocked != 2 {
		t.Fatalf("blocked events = %d: %v, want 2", blocked, err)
	}
}

func TestListAndRevokeChatAllowances(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	alice := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, alice)
	chatID := r.open()
	hidden := r.open()
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, alice, chatID, "open a task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "open1", Name: "open_task", Args: `{"goal":"Prepare Q4 deck"}`})
			return
		}
		s.delta("created")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	do := func(access chat.Access, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		r.httpMux(access).ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	if got := do(alice, http.MethodPost, "/api/chats/"+chatID+"/holds/"+holdID+"/approve", `{"allow_for_chat":true}`); got.Code != http.StatusAccepted {
		t.Fatalf("approve = %d %s", got.Code, got.Body.String())
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	var createdAt time.Time
	if err := r.owner.QueryRow(ctx, `SELECT created_at FROM chat.tool_allowances WHERE chat_id = $1::uuid AND user_id = $2::uuid AND tool = 'open_task'`, chatID, ownerUser).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	listPath := "/api/chats/" + chatID + "/allowances"
	revokePath := listPath + "/open_task"

	// 1.a Alice sees her allowance; Bob, who can view the chat, sees none.
	want := `[{"tool":"open_task","created_at":"` + createdAt.UTC().Format(time.RFC3339Nano) + `"}]` + "\n"
	if got := do(alice, http.MethodGet, listPath, ""); got.Code != http.StatusOK || got.Body.String() != want {
		t.Fatalf("alice list = %d %q, want 200 %q", got.Code, got.Body.String(), want)
	}
	bobView := chat.Access{UserID: otherUser, Allow: "chat:view", SharedView: "{" + chatID + "}", SharedEdit: "{}"}
	if got := do(bobView, http.MethodGet, listPath, ""); got.Code != http.StatusOK || got.Body.String() != "[]\n" {
		t.Fatalf("bob list = %d %q, want 200 []", got.Code, got.Body.String())
	}

	// 1.b A bad id, a missing chat, a chat Bob cannot read and a token are refused.
	missing := "018f3b2c-7a10-7c4a-8e11-ffffffffffff"
	for name, tc := range map[string]struct {
		access chat.Access
		path   string
		want   int
	}{
		"bad id":       {alice, "/api/chats/not-a-uuid/allowances", http.StatusBadRequest},
		"missing chat": {alice, "/api/chats/" + missing + "/allowances", http.StatusNotFound},
		"unreadable":   {bobView, "/api/chats/" + hidden + "/allowances", http.StatusNotFound},
	} {
		if got := do(tc.access, http.MethodGet, tc.path, ""); got.Code != tc.want {
			t.Fatalf("%s list = %d %s, want %d", name, got.Code, got.Body.String(), tc.want)
		}
	}
	bearer := httptest.NewRequest(http.MethodGet, listPath, nil)
	bearer.Header.Set("Authorization", "Bearer upmo_pat_secret")
	rec := httptest.NewRecorder()
	r.httpMux(alice).ServeHTTP(rec, bearer)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bearer list = %d, want 403", rec.Code)
	}

	// 2.b Bob cannot revoke Alice's allowance, with or without edit rights.
	bobViewEdit := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit", SharedView: "{" + chatID + "}", SharedEdit: "{}"}
	for name, access := range map[string]chat.Access{"view only": bobView, "chat:edit on a view share": bobViewEdit} {
		if got := do(access, http.MethodDelete, revokePath, ""); got.Code != http.StatusForbidden {
			t.Fatalf("bob %s revoke = %d %s, want 403", name, got.Code, got.Body.String())
		}
	}
	if _, err := r.owner.Exec(ctx, `UPDATE identity.shares SET level = 'editor' WHERE object_type = 'chat' AND object_id = $1::uuid AND user_id = $2::uuid`, chatID, otherUser); err != nil {
		t.Fatal(err)
	}
	bobEdit := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit", SharedView: "{" + chatID + "}", SharedEdit: "{" + chatID + "}"}
	if got := do(bobEdit, http.MethodDelete, revokePath, ""); got.Code != http.StatusNotFound || got.Body.String() != `{"error":"no such allowance"}`+"\n" {
		t.Fatalf("bob editor revoke = %d %q, want 404 no such allowance", got.Code, got.Body.String())
	}
	if got := do(bobView, http.MethodDelete, "/api/chats/"+hidden+"/allowances/open_task", ""); got.Code != http.StatusNotFound || got.Body.String() != `{"error":"no such chat"}`+"\n" {
		t.Fatalf("bob revoke on unreadable chat = %d %q, want 404 no such chat", got.Code, got.Body.String())
	}
	if got := do(alice, http.MethodDelete, "/api/chats/not-a-uuid/allowances/open_task", ""); got.Code != http.StatusBadRequest {
		t.Fatalf("bad id revoke = %d, want 400", got.Code)
	}
	count := func() int {
		t.Helper()
		var n int
		if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.tool_allowances WHERE chat_id = $1::uuid AND user_id = $2::uuid AND tool = 'open_task'`, chatID, ownerUser).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("alice allowance rows after bob's tries = %d, want 1", n)
	}
	if ok, err := r.store.HasAllowance(ctx, alice, chatID, "open_task"); err != nil || !ok {
		t.Fatalf("alice allowance before revoke = %v %v, want true", ok, err)
	}

	// 2.a Alice revokes it, once, audited in the same transaction.
	if got := do(alice, http.MethodDelete, revokePath, ""); got.Code != http.StatusNoContent || got.Body.Len() != 0 {
		t.Fatalf("alice revoke = %d %q, want 204", got.Code, got.Body.String())
	}
	if n := count(); n != 0 {
		t.Fatalf("alice allowance rows after revoke = %d, want 0", n)
	}
	audited := func() (int, string, string, string) {
		t.Helper()
		var n int
		var targetType, targetID, tool string
		if err := r.owner.QueryRow(ctx, `
			SELECT count(*) OVER (), target_type, target_id, changes -> 'values' -> 'tool' ->> 'from'
			FROM audit.pending WHERE action = 'chat.allowance_revoke'`).Scan(&n, &targetType, &targetID, &tool); err != nil {
			t.Fatal(err)
		}
		return n, targetType, targetID, tool
	}
	if n, targetType, targetID, tool := audited(); n != 1 || targetType != "chat" || targetID != chatID || tool != "open_task" {
		t.Fatalf("revoke audit = %d %s %s %s, want 1 chat %s open_task", n, targetType, targetID, tool, chatID)
	}
	if got := do(alice, http.MethodDelete, revokePath, ""); got.Code != http.StatusNotFound || got.Body.String() != `{"error":"no such allowance"}`+"\n" {
		t.Fatalf("second revoke = %d %q, want 404 no such allowance", got.Code, got.Body.String())
	}
	if n, _, _, _ := audited(); n != 1 {
		t.Fatalf("revoke audit rows after the second revoke = %d, want 1", n)
	}
	if got := do(alice, http.MethodGet, listPath, ""); got.Code != http.StatusOK || got.Body.String() != "[]\n" {
		t.Fatalf("alice list after revoke = %d %q, want 200 []", got.Code, got.Body.String())
	}

	// 2.c The allowance is gone for the next check and the next claim.
	if ok, err := r.store.HasAllowance(ctx, alice, chatID, "open_task"); err != nil || ok {
		t.Fatalf("alice allowance after revoke = %v %v, want false", ok, err)
	}
	if err := r.store.AllowToolForChat(ctx, alice, chatID, "save_memory"); err != nil {
		t.Fatal(err)
	}
	if err := app.Say(ctx, r.store, alice, chatID, "open another", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	claim, err := r.store.Claim(ctx, alice, r.lastJob().Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeee1")
	if err != nil || claim.State != app.ClaimGo {
		t.Fatalf("claim = %+v %v", claim.State, err)
	}
	if wantTools := map[string]bool{"save_memory": true}; !reflect.DeepEqual(claim.AllowedTools, wantTools) {
		t.Fatalf("claim allowed tools = %v, want %v", claim.AllowedTools, wantTools)
	}
}

func TestChatHeldCallTurns(t *testing.T) {
	for _, decision := range []string{"approve", "deny", "stop", "expire"} {
		t.Run(decision, func(t *testing.T) {
			ctx := context.Background()
			base, _ := newToolsRig(t)
			seedToolsIdentity(t, base)
			r := mountStream(t, base, quiet(), nil)
			owner := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
			r.setAccess(ownerUser, owner)
			id := r.open()
			r.say(id, "check and open", "")
			r.stub.reply(func(call int, s *frames) {
				if call == 1 {
					s.doneCalls("m1", 1, 1, nil, stubTool{ID: "r1", Name: "list_tasks", Args: `{"limit":2}`},
						stubTool{ID: "h1", Name: "open_task", Args: `{"goal":"Bug"}`})
					return
				}
				s.delta("answer")
				s.done("m1", 1, 1, nil)
			})
			job := r.lastJob()
			reply := job.Args.ReplyID
			s := r.stream("owner", id, nil, "")
			if err := r.run(job, 1); err != nil {
				t.Fatal(err)
			}
			s.expectDelta(reply, 0, "")
			hold := s.expect()
			if hold.event != "hold" || hold.data != "{}" {
				t.Fatalf("hold = %s", hold)
			}
			s.expectQuiet(100 * time.Millisecond)
			s.cancel()
			raw := r.response("owner", "/api/chats/"+id, 200)
			var pending struct {
				Hold  struct{ ID string }
				Lines []map[string]any
			}
			if json.Unmarshal([]byte(raw), &pending) != nil || pending.Hold.ID == "" || len(pending.Lines) != 1 ||
				pending.Lines[0]["role"] != "user" || strings.Contains(raw, "awaiting approval") {
				t.Fatalf("pending chat = %s", raw)
			}
			status, tasks := "done", "0"
			var err error
			switch decision {
			case "approve":
				tasks = "1"
				err = app.ApproveHold(ctx, r.store, owner, id, pending.Hold.ID, false)
			case "deny":
				err = app.DenyHold(ctx, r.store, owner, id, pending.Hold.ID)
			case "stop":
				status = "stopped"
				err = app.Stop(ctx, r.store, owner, id)
			case "expire":
				status = "failed"
				r.exec("UPDATE chat.holds SET created_at = now() - interval '25 hours' WHERE chat_id = $1", id)
				_, err = r.store.Sweep(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			const body = "SELECT body FROM chat.turns WHERE line_id = $1 AND seq = $2"
			block := turnRow(4, "blocked", "open_task", "")
			block["action"], block["preview"] = `change open_task (goal="Bug")`, `change open_task(goal="Bug")`
			block["is_error"], block["reason"] = true, "Needed approval"
			rows := []any{listRow(2, r.text(body, reply, 2)), block}
			if status == "done" {
				if err := r.run(r.lastJob(), 1); err != nil {
					t.Fatal(err)
				}
				output := "denied by user"
				if decision == "approve" {
					output = r.text(body, reply, 5)
					if !strings.Contains(output, "Bug") {
						t.Fatalf("result = %s", output)
					}
				}
				result := turnRow(5, "tool", "open_task", output)
				result["is_error"], result["action"], result["preview"] = decision == "deny", block["action"], block["preview"]
				rows = append(rows, result)
			}
			if got := r.text("SELECT count(*)::text FROM tasks.tasks"); got != tasks {
				t.Fatalf("tasks = %s, want %s", got, tasks)
			}
			check := func() {
				stream := r.stream("owner", id, nil, "?after="+hold.id)
				defer stream.cancel()
				line := r.checkLine(stream, "owner", id, reply, rows)
				if line["status"] != status {
					t.Fatalf("status = %v, want %s", line["status"], status)
				}
			}
			check()
			if decision == "approve" {
				r.exec("UPDATE chat.turns SET private_read = true WHERE chat_id = $1", id)
				r.shareChat(id)
				for _, item := range rows {
					row := item.(map[string]any)
					row["action"], row["preview"], row["reason"], row["output"], row["output_hidden"] = row["tool_name"], "", "", "", true
				}
				check()
			}
		})
	}
}
