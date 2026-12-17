package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const (
	// checkTimeout bounds one exists or command check; Exec caps it further.
	checkTimeout = 120 * time.Second
	// checksReserve is the turn time the core checks leave for the model call
	// and the commit; Exec's turnReserve ends the batch a minute before that.
	checksReserve = 3 * time.Minute
)

// Reasons an exists or command check is unknown.
const (
	reasonNoSandbox   = "no sandbox to run this check"
	reasonStart       = "the sandbox could not start"
	reasonOutOfTime   = "out of time"
	reasonNotRunning  = "the task is no longer running"
	reasonReplaced    = "the sandbox was replaced; earlier work is gone"
	reasonBadTarget   = "the target is not a valid workspace path"
	reasonCouldNotRun = "the check could not run"
)

// runCoreChecks runs the exists criteria of plan in the task sandbox through
// m, in plan order, with workDir as the working dir. A nil m means the task
// cannot run them. replaced reports a sandbox re-created during the checks,
// which makes every check unknown.
func runCoreChecks(ctx context.Context, m *TaskSandboxManager, taskID, workDir string, plan domain.TaskPlan) (checks []domain.Check, replaced bool) {
	var targets []string
	var pending []int
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			if criterion.Kind != domain.CheckExists {
				continue
			}
			target := strings.TrimSpace(criterion.Target)
			check := domain.Check{Name: fmt.Sprintf("u%dc%d", unit.Unit, criterion.Criterion), Unit: unit.Unit, Criterion: criterion.Criterion, Kind: criterion.Kind}
			if !domain.WorkspacePathOK(target) {
				// A stored plan can bypass AcceptPlan; never hand sandboxd such a path.
				checks = append(checks, unknownCheck(check, reasonBadTarget))
				continue
			}
			pending = append(pending, len(checks))
			checks = append(checks, check)
			targets = append(targets, target)
		}
	}
	if len(pending) == 0 {
		return checks, false
	}
	stop := func(from int, reason string) {
		for _, i := range pending[from:] {
			checks[i] = unknownCheck(checks[i], reason)
		}
	}
	if m == nil {
		stop(0, reasonNoSandbox)
		return checks, false
	}
	moved := func() bool {
		if seat, _ := m.Replaced(); seat == "" {
			return false
		}
		for i := range checks {
			checks[i] = unknownCheck(checks[i], reasonReplaced)
		}
		return true
	}
	seat, err := m.EnsureSeat(ctx, &agentloop.RunState{ObjectID: taskID})
	if moved() {
		return checks, true
	}
	if err != nil {
		stop(0, checkErrorReason(err))
		return checks, false
	}
	for n, i := range pending {
		out, err := m.Exec(ctx, seat, agentloop.SandboxCommand{Args: []string{"sh", "-c", `test -e "./$1"`, "exists", targets[n]}, Dir: workDir, Timeout: checkTimeout})
		if moved() {
			return checks, true
		}
		if err != nil {
			reason := checkErrorReason(err)
			if reason == reasonCouldNotRun {
				checks[i] = unknownCheck(checks[i], reason)
				continue
			}
			stop(n, reason)
			return checks, false
		}
		checks[i] = ranCheck(checks[i], out)
	}
	return checks, false
}

// checkErrorReason names a check error. Only reasonCouldNotRun lets the
// batch go on to the next check.
func checkErrorReason(err error) string {
	switch {
	case errors.Is(err, errNotRunning):
		return reasonNotRunning
	case errors.Is(err, errOutOfTime), errors.Is(err, context.DeadlineExceeded):
		return reasonOutOfTime
	case errors.Is(err, errSandboxStart), errors.Is(err, errSandboxStarting), errors.Is(err, errSandboxGone):
		return reasonStart
	default:
		return reasonCouldNotRun
	}
}

func unknownCheck(check domain.Check, reason string) domain.Check {
	check.Verdict, check.Code, check.Excerpt = domain.VerdictUnknown, 1, reason
	return check
}

// ranCheck is pass on exit 0, else fail, with the exit code and the
// neutralized output as its excerpt.
func ranCheck(check domain.Check, out agentloop.SandboxOutput) domain.Check {
	check.Verdict, check.Code = domain.VerdictPass, 0
	if out.ExitCode != 0 {
		check.Verdict, check.Code = domain.VerdictFail, out.ExitCode
	}
	excerpt := fmt.Sprintf("exit %d", out.ExitCode)
	if out.Stdout != "" {
		excerpt += "\nstdout: " + out.Stdout
	}
	if out.Stderr != "" {
		excerpt += "\nstderr: " + out.Stderr
	}
	check.Excerpt = truncateRunes(trustfence.NeutralizeSlot(excerpt), domain.CheckExcerptRunes)
	return check
}

// coreCriteria reports whether plan has an exists or command criterion.
func coreCriteria(plan domain.TaskPlan) bool {
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			if !app.ModelJudged(criterion.Kind) {
				return true
			}
		}
	}
	return false
}

// modelCriteria reports whether plan has a rule or citation criterion.
func modelCriteria(plan domain.TaskPlan) bool {
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			if app.ModelJudged(criterion.Kind) {
				return true
			}
		}
	}
	return false
}
