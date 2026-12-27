package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/upmo-ai/upmo/internal/kernel"
	"github.com/upmo-ai/upmo/internal/platform/writeguard"
)

// Engine runs one turn of the shared agent loop. For DefaultExecutor values
// and pointers, a non-zero Engine.OffloadAtTokens takes precedence; when it is
// zero, RunTurn uses the executor's value. Wrapping Executors must set their
// own threshold.
type Engine struct {
	Model                ModelClient
	Executor             Executor
	WritePolicy          WritePolicy
	ActionLog            ActionLog
	TurnStore            TurnStore
	Outputs              OutputStore
	Audit                AuditSink
	Timeline             TimelineSink
	FallbackPrice        *kernel.TokenPrice
	FallbackCostMicroUSD int64
	OffloadAtTokens      int
	// ContextWindow is per Engine because each Engine serves one model.
	ContextWindow int
	// MaxToolCallsPerRound caps the calls of one model response that are run;
	// later calls get an error result only. 0 is off.
	MaxToolCallsPerRound int
	Now                  func() time.Time
}

// RunTurn executes a single model turn and its tool calls, enforcing micro-USD
// escrow, exposure tracking, writeguard tightening, deterministic batch holds,
// dry_run simulation, and 3-transaction at-most-once action execution.
func (e Engine) RunTurn(ctx context.Context, run *RunState, messages []Message, system string) (TurnOutcome, error) {
	if run == nil || e.Model == nil || e.Executor == nil {
		return TurnOutcome{}, ErrInvalidConfig
	}
	switch executor := e.Executor.(type) {
	case DefaultExecutor:
		if e.OffloadAtTokens == 0 {
			e.OffloadAtTokens = executor.OffloadAtTokens
		} else {
			executor.OffloadAtTokens = e.OffloadAtTokens
			e.Executor = executor
		}
	case *DefaultExecutor:
		if executor != nil {
			configured := *executor
			if e.OffloadAtTokens == 0 {
				e.OffloadAtTokens = configured.OffloadAtTokens
			} else {
				configured.OffloadAtTokens = e.OffloadAtTokens
			}
			e.Executor = configured
		}
	}
	if run.Paused {
		return TurnOutcome{}, kernel.ErrExhausted
	}
	if run.Budgeted && (run.BudgetMicroUSD <= 0 || kernel.Remaining(run.BudgetMicroUSD, run.SpentMicroUSD) <= 0) {
		return TurnOutcome{}, kernel.ErrExhausted
	}
	if run.Catalog == nil {
		run.Catalog = NewToolCatalog(nil, nil)
	}
	nowFn := e.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	if e.ContextWindow > 0 {
		tools := run.Catalog.PromptTools()
		available := PromptMessageBudget(e.ContextWindow, system, tools)
		trimmed, trimErr := TrimMessages(ctx, e.Outputs, run, messages, e.ContextWindow, available)
		if trimErr != nil {
			return TurnOutcome{}, trimErr
		}
		messages = trimmed
		if estimateMessages(messages) > available {
			return TurnOutcome{}, ErrContextExceeded
		}
	}
	req := BuildPromptRequest(run, system, messages)
	resp, err := e.Model.Complete(ctx, req)
	if err != nil {
		return TurnOutcome{}, err
	}
	if resp.ContextWindow > 0 {
		e.ContextWindow = resp.ContextWindow
	}

	price := resp.Price
	if price == nil {
		price = e.FallbackPrice
	}
	charge, estimated, err := kernel.ResolveRunCharge(run.Budgeted, resp.CostMicroUSD, resp.Usage, price, e.FallbackCostMicroUSD)
	if err != nil {
		return TurnOutcome{}, err
	}
	if run.Budgeted {
		nextSpent, nextPaused, cerr := kernel.ChargeActual(run.BudgetMicroUSD, run.SpentMicroUSD, charge, run.Paused)
		if cerr != nil {
			return TurnOutcome{}, cerr
		}
		run.SpentMicroUSD = nextSpent
		run.Paused = nextPaused
	} else {
		run.SpentMicroUSD += charge
	}

	outcome := TurnOutcome{
		History:       cloneMessages(messages),
		AssistantText: resp.Text,
		Model:         resp.Model,
		CostMicroUSD:  charge,
		EstimatedCost: estimated,
		SpentMicroUSD: run.SpentMicroUSD,
		Paused:        run.Paused,
	}

	calls, rejects := checkCalls(run.Seq, resp.ToolCalls)
	assistantMsg := Message{
		Role:      RoleAssistant,
		Text:      resp.Text,
		ToolCalls: calls,
	}
	appended := []Message{assistantMsg}

	approvedCalls := maps.Clone(run.ApprovedCalls)
	var heldCalls []HeldCall
	for i, call := range calls {
		if rej := rejects[i]; rej.Text != "" {
			if rej.Reason != "" {
				op := ToolOp("unknown")
				if def, ok := run.Catalog.Get(call.Name); ok {
					op = def.Op
				}
				action, preview := RenderCallPreview(call.Name, op, call.Arguments)
				ev := TimelineEvent{
					Kind:     EventBlocked,
					CallID:   call.ID,
					ToolName: call.Name,
					Reason:   rej.Reason,
					Action:   action,
					Preview:  preview,
					At:       nowFn(),
				}
				outcome.BlockedEvents = append(outcome.BlockedEvents, ev)
				if err := e.emitAndAudit(ctx, run, ev); err != nil {
					return TurnOutcome{}, err
				}
			}
			appended = append(appended, Message{
				Role:     RoleTool,
				ToolName: call.Name,
				ToolID:   call.ID,
				Text:     rej.Text,
				IsError:  true,
			})
			continue
		}
		if e.MaxToolCallsPerRound > 0 && i >= e.MaxToolCallsPerRound {
			appended = append(appended, Message{
				Role:     RoleTool,
				ToolName: call.Name,
				ToolID:   call.ID,
				Text:     fmt.Sprintf("skipped: more than %d tool calls in one round", e.MaxToolCallsPerRound),
				IsError:  true,
			})
			continue
		}
		def, ok := run.Catalog.Get(call.Name)
		if !ok {
			action, preview := RenderCallPreview(call.Name, ToolOp("unknown"), call.Arguments)
			ev := TimelineEvent{
				Kind:     EventBlocked,
				CallID:   call.ID,
				ToolName: call.Name,
				Reason:   "unknown_tool",
				Action:   action,
				Preview:  preview,
				At:       nowFn(),
			}
			outcome.BlockedEvents = append(outcome.BlockedEvents, ev)
			if err := e.emitAndAudit(ctx, run, ev); err != nil {
				return TurnOutcome{}, err
			}
			appended = append(appended, Message{
				Role:     RoleTool,
				ToolName: call.Name,
				ToolID:   call.ID,
				Text:     "unknown or inactive tool",
				IsError:  true,
			})
			continue
		}

		isMutating := def.Op == OpChange || def.Op == OpDelete || (def.External && def.Op != OpRead)
		if isMutating {
			dec, err := e.evaluateWriteVerdict(ctx, run, call, def)
			if err != nil {
				return TurnOutcome{}, err
			}
			verdict, target, reason := dec.Verdict, dec.Resource, dec.Reason
			if verdict == "block" {
				action, preview := RenderCallPreview(call.Name, def.Op, call.Arguments)
				ev := TimelineEvent{
					Kind:            EventBlocked,
					CallID:          call.ID,
					ToolName:        call.Name,
					Reason:          firstNonEmpty(reason, "blocked"),
					Action:          action,
					Preview:         preview,
					UntrustedOrigin: run.Exposure.Tainted && len(DetectNovelSinks(call.Arguments)) > 0,
					At:              nowFn(),
				}
				outcome.BlockedEvents = append(outcome.BlockedEvents, ev)
				if err := e.emitAndAudit(ctx, run, ev); err != nil {
					return TurnOutcome{}, err
				}
				appended = append(appended, Message{
					Role:     RoleTool,
					ToolName: call.Name,
					ToolID:   call.ID,
					Text:     fmt.Sprintf("blocked: %s", ev.Reason),
					IsError:  true,
				})
				continue
			}

			// A self-idempotent tool never answers from a prior reply's result.
			if !run.DryRun && !def.SelfIdempotent {
				msg, handled, rerr := e.replayMutating(ctx, run, call, def)
				if rerr != nil {
					return TurnOutcome{}, rerr
				}
				if handled {
					appended = append(appended, msg)
					continue
				}
			}

			if run.DryRun {
				held := BuildHeldCall(call, def, target, run.Exposure.Tainted)
				action, preview, synthetic := DryRunResult(call.Name, def.Op, call.Arguments, held.UntrustedOrigin)
				// Only external mutating calls hit ActionLog; internal writes still honor DryRun simulation.
				if def.External && e.ActionLog != nil {
					if rerr := e.ActionLog.RecordSimulated(ctx, ActionRecord{
						CallID:          ScopedCallID(run.Seq, call.ID),
						RunID:           run.RunID,
						ObjectID:        run.ObjectID,
						UserID:          run.UserID,
						ToolName:        call.Name,
						Action:          action,
						Preview:         preview,
						State:           ActionStateSimulated,
						UntrustedOrigin: held.UntrustedOrigin,
						DryRun:          true,
						ExecutedAt:      nowFn(),
						UserLineID:      run.UserLineID,
						ArgsDigest:      held.ArgsDigest,
					}); rerr != nil {
						return TurnOutcome{}, rerr
					}
				}
				ev := TimelineEvent{
					Kind:            EventSimulated,
					CallID:          call.ID,
					ToolName:        call.Name,
					Reason:          "dry_run",
					Action:          action,
					Preview:         preview,
					UntrustedOrigin: held.UntrustedOrigin,
					DryRun:          true,
					At:              nowFn(),
				}
				outcome.SimulatedEvents = append(outcome.SimulatedEvents, ev)
				if err := e.emitAndAudit(ctx, run, ev); err != nil {
					return TurnOutcome{}, err
				}
				appended = append(appended, Message{
					Role:     RoleTool,
					ToolName: call.Name,
					ToolID:   call.ID,
					Text:     synthetic,
				})
				continue
			}

			held := BuildHeldCall(call, def, target, run.Exposure.Tainted)
			if verdict == string(writeguard.Ask) {
				if dec.Action != "" {
					held.Action = dec.Action
				}
				if dec.Preview != "" {
					held.Preview = dec.Preview
				}
				held.AgentID = run.AgentID
				expectedDigest, approved := approvedCalls[call.ID]
				if !approved || expectedDigest == "" || expectedDigest != held.ArgsDigest {
					heldCalls = append(heldCalls, held)
					ev := TimelineEvent{
						Kind:            EventBlocked,
						CallID:          call.ID,
						ToolName:        call.Name,
						Reason:          "ask",
						Action:          held.Action,
						Preview:         held.Preview,
						UntrustedOrigin: held.UntrustedOrigin,
						At:              nowFn(),
					}
					outcome.BlockedEvents = append(outcome.BlockedEvents, ev)
					if err := e.emitAndAudit(ctx, run, ev); err != nil {
						return TurnOutcome{}, err
					}
					appended = append(appended, Message{
						Role:            RoleTool,
						ToolName:        call.Name,
						ToolID:          call.ID,
						Text:            "awaiting approval",
						HeldPlaceholder: true,
					})
					continue
				}
				delete(approvedCalls, call.ID)
			}

			if def.External {
				// Allowed (or explicitly approved): enforce 3-tx at-most-once execution.
				if e.ActionLog == nil {
					return TurnOutcome{}, fmt.Errorf("%w: ActionLog required for mutating external write", ErrInvalidConfig)
				}
				var res ToolResult
				err = ExecuteAtMostOnce(ctx, e.ActionLog, ActionRecord{
					CallID:          ScopedCallID(run.Seq, call.ID),
					RunID:           run.RunID,
					ObjectID:        run.ObjectID,
					UserID:          run.UserID,
					ToolName:        call.Name,
					Action:          held.Action,
					Preview:         held.Preview,
					UntrustedOrigin: held.UntrustedOrigin,
					ExecutedAt:      nowFn(),
					UserLineID:      run.UserLineID,
					ArgsDigest:      held.ArgsDigest,
				}, func(ctx context.Context, idempotencyKey string) (string, error) {
					callWithKey := call
					callWithKey.IdempotencyKey = idempotencyKey
					var execErr error
					res, execErr = e.Executor.Execute(ctx, run, callWithKey)
					return res.ResponseDigest, execErr
				})
				if errors.Is(err, ErrDuplicateAction) {
					ev := TimelineEvent{
						Kind:     EventBlocked,
						CallID:   call.ID,
						ToolName: call.Name,
						Reason:   "duplicate_call_id",
						Action:   held.Action,
						Preview:  held.Preview,
						At:       nowFn(),
					}
					outcome.BlockedEvents = append(outcome.BlockedEvents, ev)
					if eerr := e.emitAndAudit(ctx, run, ev); eerr != nil {
						return TurnOutcome{}, eerr
					}
					appended = append(appended, Message{
						Role:     RoleTool,
						ToolName: call.Name,
						ToolID:   call.ID,
						Text:     err.Error(),
						IsError:  true,
					})
					continue
				}
				if err != nil && res.Output == "" {
					res.Output = err.Error()
					res.IsError = true
				}
				msg, oerr := e.finalizeToolResult(ctx, run, call, res)
				if oerr != nil {
					return TurnOutcome{}, oerr
				}
				appended = append(appended, msg)
				continue
			}
		}

		// Non-external or read-only tool execution.
		res, execErr := e.Executor.Execute(ctx, run, call)
		if execErr != nil && res.Output == "" {
			res.Output = execErr.Error()
			res.IsError = true
		}
		msg, oerr := e.finalizeToolResult(ctx, run, call, res)
		if oerr != nil {
			return TurnOutcome{}, oerr
		}
		appended = append(appended, msg)
	}

	outcome.Exposure = run.Exposure
	outcome.Appended = appended
	outcome.History = append(outcome.History, appended...)

	// The tools are read after the loop so discovered tools count. The newest
	// assistant message holds this turn's calls, so the trim keeps this turn's
	// results; it may save outputs, which all return before tx3 opens.
	if e.ContextWindow > 0 {
		budget := PostTurnBudget(e.ContextWindow, system, run.Catalog.PromptTools())
		trimmed, err := TrimMessages(ctx, e.Outputs, run, outcome.History, e.ContextWindow, budget)
		if err != nil {
			return TurnOutcome{}, err
		}
		outcome.History = trimmed
	}

	enqueueNext := false
	switch {
	case len(heldCalls) > 0:
		batch := BuildBatchHold("ask", heldCalls)
		outcome.Hold = &batch
		outcome.Status = TurnWaitingApproval
	case run.Paused:
		outcome.Status = TurnBudgetExhausted
	case len(resp.ToolCalls) > 0:
		outcome.Status = TurnContinue
		enqueueNext = true
	default:
		outcome.Status = TurnDone
	}

	if e.TurnStore != nil {
		commit := TurnCommit{
			RunID:                run.RunID,
			ObjectID:             run.ObjectID,
			UserID:               run.UserID,
			SeqStart:             run.Seq + 1,
			Messages:             appended,
			History:              outcome.History,
			Status:               outcome.Status,
			Model:                resp.Model,
			InputTokens:          int(resp.Usage.InputTokens),
			OutputTokens:         int(resp.Usage.OutputTokens),
			CostMicroUSD:         charge,
			SpentMicroUSD:        run.SpentMicroUSD,
			Paused:               run.Paused,
			Exposure:             run.Exposure,
			Hold:                 outcome.Hold,
			BlockedEvents:        outcome.BlockedEvents,
			SimulatedEvents:      outcome.SimulatedEvents,
			EnqueueNext:          enqueueNext,
			ReportedCostMicroUSD: resp.CostMicroUSD,
			CacheReadTokens:      int(resp.Usage.CacheReadTokens),
			CacheWriteTokens:     int(resp.Usage.CacheWriteTokens),
			ReasoningTokens:      int(resp.Usage.ReasoningTokens),
			UsageArrived:         resp.UsageArrived,
			PriceSource:          resp.PriceSource,
			Estimated:            resp.Estimated,
			ContextWindow:        resp.ContextWindow,
		}
		if err := e.TurnStore.CommitTurnAndEnqueue(ctx, commit); err != nil {
			return TurnOutcome{}, err
		}
		run.Seq += len(appended)
	}
	run.ApprovedCalls = approvedCalls
	return outcome, nil
}

// evaluateWriteVerdict returns the policy's decision with Verdict tightened
// by writeguard.
func (e Engine) evaluateWriteVerdict(ctx context.Context, run *RunState, call ToolCall, def ToolDef) (PolicyDecision, error) {
	base := string(writeguard.Ask)
	var dec PolicyDecision
	if e.WritePolicy != nil {
		got, derr := e.WritePolicy.Decide(ctx, run.UserID, call.Name, def.Op, call.Arguments)
		if derr != nil {
			return PolicyDecision{}, derr
		}
		dec = got
		switch dec.Verdict {
		case "":
			// Keep default "ask".
		case string(writeguard.Allow), string(writeguard.Ask), "block":
			base = dec.Verdict
		default:
			if dec.Reason == "" {
				dec.Reason = "invalid_policy_verdict"
			}
			dec.Verdict = "block"
			return dec, nil
		}
	}
	dec.Verdict = writeguard.Tighten(base, writeguard.Exposure{
		Untrusted: run.Exposure.Tainted,
		Private:   run.Exposure.PrivateRead,
		External:  def.External,
	})
	if dec.Verdict == string(writeguard.Ask) && base != string(writeguard.Ask) && dec.Reason == "" {
		dec.Reason = "untrusted_write_guard"
	}
	return dec, nil
}

// replayMutating serves a mutating call from an earlier done action on the
// same user line, before a new dial begins. A call still dialing is an error
// result so the two runs do not both execute it.
func (e Engine) replayMutating(ctx context.Context, run *RunState, call ToolCall, def ToolDef) (Message, bool, error) {
	res, found, err := CachedMutating(ctx, e.ActionLog, ActionRecord{
		CallID:     ScopedCallID(run.Seq, call.ID),
		RunID:      run.RunID,
		ObjectID:   run.ObjectID,
		UserID:     run.UserID,
		ToolName:   call.Name,
		UserLineID: run.UserLineID,
		ArgsDigest: CallDigest(call.Name, def.Op, call.Arguments),
	})
	if err != nil {
		if errors.Is(err, ErrDuplicateAction) {
			return Message{Role: RoleTool, ToolName: call.Name, ToolID: call.ID, Text: err.Error(), IsError: true}, true, nil
		}
		return Message{}, false, err
	}
	if !found {
		return Message{}, false, nil
	}
	msg, ferr := e.finalizeToolResult(ctx, run, call, res)
	if ferr != nil {
		return Message{}, false, ferr
	}
	msg.Replay = true
	return msg, true, nil
}

func (e Engine) finalizeToolResult(ctx context.Context, run *RunState, call ToolCall, res ToolResult) (Message, error) {
	run.Exposure.Observe(res.Untrusted, res.Private)
	if len(res.DiscoveredTools) > 0 && run.Catalog != nil {
		run.Catalog.Append(res.DiscoveredTools...)
	}
	text, offloaded, err := res.Output, false, error(nil)
	if call.Name != toolRetrieveOutput {
		text, offloaded, err = MaybeOffload(ctx, e.Outputs, run, call.Name, res.Output, res.Untrusted, e.OffloadAtTokens)
	}
	if err != nil {
		return Message{}, err
	}
	return Message{
		Role:     RoleTool,
		ToolName: call.Name,
		ToolID:   call.ID,
		Text:     text,
		IsError:  res.IsError,
		Offload:  offloaded,
	}, nil
}

func (e Engine) emitAndAudit(ctx context.Context, run *RunState, ev TimelineEvent) error {
	if e.Timeline != nil {
		if err := e.Timeline.Emit(ctx, run, ev); err != nil {
			return err
		}
	}
	if e.Audit != nil {
		if err := e.Audit.Record(ctx, run, ev); err != nil {
			return err
		}
	}
	return nil
}

// callReject is the answer a call gets instead of running. Reason is the
// blocked event reason; it is empty for a call answered without an event.
type callReject struct {
	Reason, Text string
}

// checkCalls returns the round's calls with missing or duplicate ids
// rewritten and NUL arguments cleared, so the stored assistant message and
// the tool messages agree, and the answer for each rejected call.
func checkCalls(seq int, in []ToolCall) ([]ToolCall, []callReject) {
	calls := slices.Clone(in)
	rejects := make([]callReject, len(calls))
	taken := make(map[string]bool, len(calls))
	for _, call := range calls {
		taken[strings.TrimSpace(call.ID)] = true
	}
	seen := make(map[string]bool, len(calls))
	for i := range calls {
		id := strings.TrimSpace(calls[i].ID)
		switch {
		case id == "" || strings.ContainsRune(id, 0):
			rejects[i].Reason = "missing_call_id"
		case seen[ScopedCallID(seq, id)]:
			rejects[i].Reason = "duplicate_call_id"
		default:
			seen[ScopedCallID(seq, id)] = true
		}
		if rejects[i].Reason != "" {
			rejects[i].Text = "blocked: " + rejects[i].Reason
			newID := fmt.Sprintf("rejected_%d_%d", seq, i)
			for taken[newID] {
				newID += "_"
			}
			taken[newID] = true
			calls[i].ID = newID
		}
		// An id reject wins the tool message and blocked event, but NUL args
		// are still cleared to {} so the Postgres jsonb write never fails.
		if hasNUL(calls[i].Arguments) {
			calls[i].Arguments = json.RawMessage(`{}`)
			if rejects[i].Text == "" {
				rejects[i].Text = "invalid arguments: NUL character"
			}
		}
	}
	return calls, rejects
}

// hasNUL reports a 0x00 byte in args, or a U+0000 in any decoded string or
// key of args that parse; an escaped backslash before u0000 is not one.
func hasNUL(args json.RawMessage) bool {
	if bytes.IndexByte(args, 0) >= 0 {
		return true
	}
	// Unclosed or multi-value args keep today's path; the decoder would read past them.
	if !json.Valid(args) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	found := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return found
		}
		if err != nil {
			return false
		}
		// Every token is seen, so a value a repeated key overwrites still counts.
		if s, ok := tok.(string); ok && strings.ContainsRune(s, 0) {
			found = true
		}
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// MarshalBatchHoldJSON encodes calls as JSON for storage or inspection.
func MarshalBatchHoldJSON(h BatchHold) (json.RawMessage, error) {
	return json.Marshal(h)
}
