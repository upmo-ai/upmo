package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
)

// LoadImages reads prompt image bytes under the chat's current view access.
func (s Store) LoadImages(ctx context.Context, access app.Access, chatID string, ids []string) (map[string][]byte, error) {
	if len(ids) == 0 {
		return map[string][]byte{}, nil
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return nil, app.ErrGone
	}
	unique := make(map[string]bool, len(ids))
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil {
			return nil, app.ErrGone
		}
		unique[id] = true
	}
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT id::text, bytes FROM chat.images
		WHERE chat_id = $1::uuid AND id = ANY($2::uuid[])`, chatID, ids)
	if err != nil {
		return nil, fmt.Errorf("chat: load images: %w", err)
	}
	defer rows.Close()
	images := make(map[string][]byte, len(unique))
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, fmt.Errorf("chat: load image: %w", err)
		}
		images[id] = data
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chat: load images: %w", err)
	}
	if len(images) != len(unique) {
		return nil, app.ErrGone
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return images, nil
}

// lockChat locks the chat row for a write and tells a chat that is gone from
// one this person can only view. The lock is FOR NO KEY UPDATE, so it never
// blocks the key share the foreign keys of deltas, lines and turns take on the
// chat row. Two replies of one chat are reserved one at a time under this lock.
func lockChat(ctx context.Context, tx pgx.Tx, chatID string) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM chat.chats WHERE id = $1::uuid FOR NO KEY UPDATE`, chatID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return goneOrSay(ctx, tx, chatID)
	}
	if err != nil {
		return fmt.Errorf("chat: lock: %w", err)
	}
	return nil
}

// historyLinesTx loads the transcript a round-1 reply sends: every earlier
// exchange, each answer right after the user line it answers, without failed
// or stopped replies and without an older done reply once a newer done reply
// to the same user line exists. ErrNoLine when the user line is not there.
func historyLinesTx(ctx context.Context, tx pgx.Tx, chatID, lineID string, summaryUpToSeq int) ([]app.Line, bool, error) {
	var userSeq int
	err := tx.QueryRow(ctx, `
		SELECT seq FROM chat.lines
		WHERE id = $1::uuid AND chat_id = $2::uuid AND role = 'user'`, lineID, chatID).Scan(&userSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, app.ErrNoLine
	}
	if err != nil {
		return nil, false, fmt.Errorf("chat: reply line: %w", err)
	}
	oldLine := userSeq <= summaryUpToSeq

	query := `
		SELECT ` + lineColumnsFor("NULL::uuid") + `
		FROM chat.lines AS line
		LEFT JOIN chat.lines AS asked ON asked.id = line.reply_to
		WHERE line.chat_id = $1::uuid`
	if !oldLine {
		query += ` AND COALESCE(asked.seq, line.seq) > $3`
	}
	query += ` AND COALESCE(asked.seq, line.seq) <= $2
		  AND line.status NOT IN ('failed', 'stopped')
		  AND NOT (
		        line.role = 'assistant' AND line.status = 'done' AND EXISTS (
		        SELECT 1 FROM chat.lines AS later
		        WHERE later.reply_to = line.reply_to AND later.status = 'done' AND later.seq > line.seq))
		ORDER BY COALESCE(asked.seq, line.seq), (line.role = 'assistant'), line.seq`
	rows, err := tx.Query(ctx, query, chatID, userSeq, summaryUpToSeq)
	if err != nil {
		return nil, false, fmt.Errorf("chat: reply history: %w", err)
	}
	defer rows.Close()
	var lines []app.Line
	for rows.Next() {
		line, err := scanLine(rows)
		if err != nil {
			return nil, false, err
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("chat: reply history: %w", err)
	}
	rows.Close()
	if err := hydrateAttachmentsTx(ctx, tx, chatID, lines); err != nil {
		return nil, false, err
	}
	return lines, oldLine, nil
}

func hydrateAttachmentsTx(ctx context.Context, tx pgx.Tx, chatID string, lines []app.Line) error {
	var lineIDs []string
	for _, line := range lines {
		if line.Role == domain.RoleUser && len(line.Attachments) > 0 {
			lineIDs = append(lineIDs, line.ID)
		}
	}
	if len(lineIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, body FROM chat.findings
		WHERE chat_id = $1::uuid AND kind = 'attachment' AND line_id = ANY($2::uuid[])`,
		chatID, lineIDs)
	if err != nil {
		return fmt.Errorf("chat: attachment findings: %w", err)
	}
	defer rows.Close()
	extracted := map[string]string{}
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return fmt.Errorf("chat: attachment findings: %w", err)
		}
		extracted[id] = body
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("chat: attachment findings: %w", err)
	}
	for i := range lines {
		for j := range lines[i].Attachments {
			if body, ok := extracted[lines[i].Attachments[j].ID]; ok {
				lines[i].Attachments[j].Extracted = body
			}
		}
	}
	return nil
}

// Claim takes the run's current round under the chat's lock and hands the
// worker the round: the messages to send and the state the earlier rounds
// left. ErrGone and ErrSay mean the person can no longer write to the chat;
// ErrNoLine that the run or its line is not there.
func (s Store) Claim(ctx context.Context, access app.Access, job app.ReplyJobArgs, token string) (app.Claim, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.Claim{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChat(ctx, tx, job.ChatID); err != nil {
		return app.Claim{}, err
	}
	var vis, team string
	var private bool
	var exposure agentloop.ExposureState
	var rollingSummary, summaryLineID string
	var summarySeq int
	if err := tx.QueryRow(ctx, `SELECT visibility, COALESCE(visibility_team_id::text, ''), tainted, private_read, visibility = 'private' AND NOT EXISTS (SELECT 1 FROM identity.shares WHERE object_type = 'chat' AND object_id = chat.chats.id), rolling_summary, COALESCE(summary_up_to_line_id::text, ''), summary_up_to_seq FROM chat.chats WHERE id = $1::uuid`, job.ChatID).Scan(&vis, &team, &exposure.Tainted, &exposure.PrivateRead, &private, &rollingSummary, &summaryLineID, &summarySeq); err != nil {
		return app.Claim{}, fmt.Errorf("chat: claim scope: %w", err)
	}
	var workspaceName, workspaceTZ string
	if err := tx.QueryRow(ctx, `SELECT name, identity.workspace_time_zone() FROM identity.workspace WHERE id = true`).Scan(&workspaceName, &workspaceTZ); err != nil {
		return app.Claim{}, fmt.Errorf("chat: claim workspace: %w", err)
	}
	claim := app.Claim{
		Job:               job,
		Token:             token,
		Exposure:          exposure,
		RollingSummary:    rollingSummary,
		SummaryUpToLineID: summaryLineID,
		SummaryUpToSeq:    summarySeq,
		Private:           private,
		WorkspaceName:     workspaceName,
		WorkspaceTimeZone: workspaceTZ,
		Scope: agentloop.AccessScope{
			UserID:           access.UserID,
			Allow:            access.Allow,
			ObjectID:         job.ChatID,
			ObjectVisibility: agentloop.Visibility(vis),
			VisibilityTeamID: team,
		},
	}
	var state, lineID string
	var round, claimRound, roundSeq int
	var createdAt time.Time
	var history []byte
	err = tx.QueryRow(ctx, `
		SELECT state, round, claim_round, round_seq, line_id::text, created_at, model, history
		FROM chat.runs WHERE id = $1::uuid AND chat_id = $2::uuid FOR UPDATE`,
		job.ReplyID, job.ChatID).Scan(&state, &round, &claimRound, &roundSeq, &lineID, &createdAt, &claim.Model, &history)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Claim{}, app.ErrNoLine
	}
	if err != nil {
		return app.Claim{}, fmt.Errorf("chat: claim run: %w", err)
	}
	if lineID != job.LineID {
		return app.Claim{}, app.ErrNoLine
	}
	if job.Round > 1 && job.ResumedHoldID != "" {
		var holdID, holdState string
		var holdTurnSeq int
		var calls [][]byte
		if err := tx.QueryRow(ctx, `SELECT id::text, state, hold_turn_seq, calls FROM chat.holds WHERE id = $1::uuid AND chat_id = $2::uuid AND line_id = $3::uuid AND state IN ('approved', 'denied')`, job.ResumedHoldID, job.ChatID, job.ReplyID).Scan(&holdID, &holdState, &holdTurnSeq, &calls); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return app.Claim{}, app.ErrNoHold
			}
			return app.Claim{}, fmt.Errorf("chat: decided hold: %w", err)
		}
		holdCalls := make([]agentloop.HeldCall, 0, len(calls))
		for _, raw := range calls {
			var call agentloop.HeldCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return app.Claim{}, err
			}
			holdCalls = append(holdCalls, call)
		}
		claim.DecidedHold = &app.DecidedHold{ID: holdID, State: holdState, HoldTurnSeq: holdTurnSeq, Calls: holdCalls}
	}
	claim.CreatedAt = createdAt

	switch {
	case state != "running" || round >= job.Round:
		claim.State = app.ClaimDone
		return claim, tx.Commit(ctx)
	case round != job.Round-1:
		return app.Claim{}, app.ErrNoLine
	case claimRound == job.Round && claim.DecidedHold == nil:
		claim.State = app.ClaimRescue
	default:
		claim.State = app.ClaimGo
	}

	if _, err := tx.Exec(ctx, `UPDATE chat.runs SET claim = $2::uuid, claim_round = $3 WHERE id = $1::uuid`, job.ReplyID, token, job.Round); err != nil {
		return app.Claim{}, fmt.Errorf("chat: claim: %w", err)
	}
	if claim.State == app.ClaimGo && job.Round == 1 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat.deltas (chat_id, line_id, seq, kind, body)
			VALUES ($1::uuid, $2::uuid, 0, 'text', '')`, job.ChatID, job.ReplyID); err != nil {
			return app.Claim{}, fmt.Errorf("chat: reply start: %w", err)
		}
	}
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(max(seq), 0), COALESCE(sum(char_length(body)) FILTER (WHERE kind = 'text'), 0)
		FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid`,
		job.ChatID, job.ReplyID).Scan(&claim.DeltaSeq, &claim.BodyRunes); err != nil {
		return app.Claim{}, fmt.Errorf("chat: claim deltas: %w", err)
	}
	if claim.State == app.ClaimGo {
		// The round starts here: notices of earlier rounds never name its model.
		roundSeq = claim.DeltaSeq
		if _, err := tx.Exec(ctx, `UPDATE chat.runs SET round_seq = $2 WHERE id = $1::uuid`, job.ReplyID, roundSeq); err != nil {
			return app.Claim{}, fmt.Errorf("chat: claim: %w", err)
		}
	}
	attempts, model, err := noticesTx(ctx, tx, job.ChatID, job.ReplyID, roundSeq)
	if err != nil {
		return app.Claim{}, err
	}
	claim.Attempts = attempts
	if model != "" {
		claim.Model = model
	}
	lookupModel := job.PinModel
	if lookupModel == "" {
		lookupModel = claim.Model
	}
	if lookupModel == "" {
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT model FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant' ORDER BY seq DESC LIMIT 1), '')`, job.ChatID).Scan(&lookupModel); err != nil {
			return app.Claim{}, fmt.Errorf("chat: latest model: %w", err)
		}
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT context_window FROM gateway.prices WHERE model = $1 AND context_window > 0 ORDER BY vendor LIMIT 1), $2)`, lookupModel, gateway.DefaultContextWindow).Scan(&claim.ContextWindow); err != nil {
		return app.Claim{}, fmt.Errorf("chat: context window: %w", err)
	}
	if claim.State == app.ClaimGo {
		claim.AllowedTools = map[string]bool{}
		if !claim.Exposure.Tainted {
			rows, err := tx.Query(ctx, `SELECT tool FROM chat.tool_allowances WHERE chat_id = $1::uuid AND user_id = $2::uuid`, job.ChatID, access.UserID)
			if err != nil {
				return app.Claim{}, fmt.Errorf("chat: claim allowances: %w", err)
			}
			for rows.Next() {
				var tool string
				if err := rows.Scan(&tool); err != nil {
					rows.Close()
					return app.Claim{}, fmt.Errorf("chat: claim allowance: %w", err)
				}
				claim.AllowedTools[tool] = true
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return app.Claim{}, fmt.Errorf("chat: claim allowances: %w", err)
			}
		}
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(max(seq), 0) FROM (
				SELECT seq FROM chat.turns WHERE chat_id = $1::uuid
				UNION ALL
				SELECT seq FROM chat.redacted_turn_metadata($1::uuid)
			) AS turns`, job.ChatID).Scan(&claim.TurnSeq); err != nil {
			return app.Claim{}, fmt.Errorf("chat: claim turns: %w", err)
		}
		if job.Round == 1 {
			lines, oldLine, err := historyLinesTx(ctx, tx, job.ChatID, job.LineID, claim.SummaryUpToSeq)
			if err != nil {
				return app.Claim{}, err
			}
			claim.Lines = lines
			if oldLine {
				claim.RollingSummary = ""
			}
		} else if history != nil {
			if err := json.Unmarshal(history, &claim.History); err != nil {
				return app.Claim{}, fmt.Errorf("chat: claim history: %w", err)
			}
		}
	}
	return claim, tx.Commit(ctx)
}

// noticesTx reads the status notices of a reply as the attempts they announce,
// and the next model of the last one after roundSeq: the current round's own.
// An earlier round's failover says nothing of the model a later round used.
func noticesTx(ctx context.Context, tx pgx.Tx, chatID, runID string, roundSeq int) ([]domain.Attempt, string, error) {
	rows, err := tx.Query(ctx, `
		SELECT seq, body FROM chat.deltas
		WHERE chat_id = $1::uuid AND line_id = $2::uuid AND kind = 'status'
		ORDER BY seq`, chatID, runID)
	if err != nil {
		return nil, "", fmt.Errorf("chat: reply notices: %w", err)
	}
	defer rows.Close()
	var attempts []domain.Attempt
	var model string
	for rows.Next() {
		var seq int
		var body string
		if err := rows.Scan(&seq, &body); err != nil {
			return nil, "", fmt.Errorf("chat: reply notice: %w", err)
		}
		var notice app.Notice
		if err := json.Unmarshal([]byte(body), &notice); err != nil {
			return nil, "", fmt.Errorf("chat: reply notice: %w", err)
		}
		attempts = append(attempts, domain.Attempt{Model: notice.FailedModel, Class: notice.Class})
		if seq > roundSeq {
			model = notice.NextModel
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("chat: reply notices: %w", err)
	}
	return attempts, model, nil
}

// PutDelta stores one row of a reply that is streaming, fenced by the claim:
// only the worker that owns the round may write. A write after a takeover gets
// ErrFenced.
func (s Store) PutDelta(ctx context.Context, access app.Access, claim app.Claim, seq int, kind, body string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	err = tx.QueryRow(ctx, `
		SELECT 1 FROM chat.runs
		WHERE id = $1::uuid AND chat_id = $2::uuid AND claim = $3::uuid AND state = 'running'
		FOR SHARE`, claim.Job.ReplyID, claim.Job.ChatID, claim.Token).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return fenceErr(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID)
	}
	if err != nil {
		return fmt.Errorf("chat: delta fence: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO chat.deltas (chat_id, line_id, seq, kind, body)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5)`, claim.Job.ChatID, claim.Job.ReplyID, seq, kind, body); err != nil {
		return fmt.Errorf("chat: delta: %w", err)
	}
	return tx.Commit(ctx)
}

// fenceErr tells a run that is there from one that is gone: ErrFenced for a
// run the editor still sees, goneOrSay otherwise.
func fenceErr(ctx context.Context, tx pgx.Tx, chatID, runID string) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat.runs WHERE id = $1::uuid AND chat_id = $2::uuid)`, runID, chatID).Scan(&exists); err != nil {
		return fmt.Errorf("chat: fence: %w", err)
	}
	if exists {
		return app.ErrFenced
	}
	return goneOrSay(ctx, tx, chatID)
}

// fenceTx holds the run row and checks that this worker still owns the round,
// under the chat's lock already held.
func fenceTx(ctx context.Context, tx pgx.Tx, claim app.Claim) error {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1 FROM chat.runs
		WHERE id = $1::uuid AND chat_id = $2::uuid AND state = 'running'
		  AND claim = $3::uuid AND round = $4 - 1
		FOR UPDATE`, claim.Job.ReplyID, claim.Job.ChatID, claim.Token, claim.Job.Round).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrFenced
	}
	if err != nil {
		return fmt.Errorf("chat: fence: %w", err)
	}
	return nil
}

func (s Store) SaveHistory(ctx context.Context, access app.Access, claim app.Claim, messages, appended []agentloop.Message, seqStart int, exposure agentloop.ExposureState) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChat(ctx, tx, claim.Job.ChatID); err != nil {
		return err
	}
	if err := fenceTx(ctx, tx, claim); err != nil {
		return err
	}
	if len(appended) > 0 {
		if err := InsertTurnRows(ctx, tx, agentloop.TurnCommit{RunID: claim.Job.ReplyID, ObjectID: claim.Job.ChatID, UserID: access.UserID, SeqStart: seqStart, Messages: appended, Exposure: exposure, Model: claim.Model}); err != nil {
			return err
		}
	}
	if exposure.Tainted || exposure.PrivateRead {
		if _, err := tx.Exec(ctx, `SELECT chat.advance_chat_exposure($1::uuid, $2, $3)`, claim.Job.ChatID, exposure.Tainted, exposure.PrivateRead); err != nil {
			return fmt.Errorf("chat: save history exposure: %w", err)
		}
	}
	raw, err := json.Marshal(messages)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE chat.runs SET history = $2::jsonb WHERE id = $1::uuid`, claim.Job.ReplyID, raw); err != nil {
		return fmt.Errorf("chat: save history: %w", err)
	}
	return tx.Commit(ctx)
}

func (s Store) SaveCachedToolOutput(ctx context.Context, scope agentloop.AccessScope, chatID, replyID, authorUserID, toolName, scopedCallID string, res agentloop.ToolResult) error {
	raw, err := json.Marshal(struct {
		Output                      string
		IsError, Untrusted, Private bool
	}{res.Output, res.IsError, res.Untrusted, res.Private})
	if err != nil {
		return err
	}
	return s.NarrowedTx(ctx, scope, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO chat.findings (chat_id, line_id, kind, title, body, source_ref, untrusted, private_read, author_id) VALUES ($1::uuid, $2::uuid, 'output', $3, $4, $5, $6, $7, $8::uuid)`, chatID, replyID, toolName, string(raw), scopedCallID, res.Untrusted, res.Private, authorUserID)
		return err
	})
}

func (s Store) LoadCachedToolOutput(ctx context.Context, scope agentloop.AccessScope, chatID, replyID, toolName, argsDigest, scopedCallID string) (agentloop.ToolResult, bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return agentloop.ToolResult{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := agentloop.ApplyRLSTx(ctx, tx, agentloop.NarrowRLS(scope)); err != nil {
		return agentloop.ToolResult{}, false, err
	}
	var raw string
	err = tx.QueryRow(ctx, `SELECT finding.body FROM chat.action_logs log JOIN chat.findings finding ON finding.chat_id = log.chat_id AND finding.line_id = log.scope_id AND finding.source_ref = log.call_id AND finding.kind = 'output' WHERE log.scope_id = $1::uuid AND log.call_id = $2 AND log.state IN ('done', 'failed') AND log.chat_id = $3::uuid AND log.tool_name = $4 AND log.args_digest = $5`, replyID, scopedCallID, chatID, toolName, argsDigest).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return agentloop.ToolResult{}, false, nil
	}
	if err != nil {
		return agentloop.ToolResult{}, false, err
	}
	var cached struct {
		Output                      string
		IsError, Untrusted, Private bool
	}
	if err := json.Unmarshal([]byte(raw), &cached); err != nil {
		return agentloop.ToolResult{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return agentloop.ToolResult{}, false, err
	}
	return agentloop.ToolResult{Output: cached.Output, IsError: cached.IsError, Untrusted: cached.Untrusted, Private: cached.Private}, true, nil
}

// LoadDialRecord reads the action log row of one call of the reply and the
// newest output saved for it, in any state, so a crashed self-idempotent call
// can be recovered.
func (s Store) LoadDialRecord(ctx context.Context, scope agentloop.AccessScope, chatID, replyID, scopedCallID string) (app.DialRecord, bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return app.DialRecord{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := agentloop.ApplyRLSTx(ctx, tx, agentloop.NarrowRLS(scope)); err != nil {
		return app.DialRecord{}, false, err
	}
	var rec app.DialRecord
	var raw *string
	err = tx.QueryRow(ctx, `SELECT log.state, log.tool_name, log.args_digest, finding.body FROM chat.action_logs log
		LEFT JOIN LATERAL (SELECT f.body FROM chat.findings f WHERE f.chat_id = log.chat_id AND f.line_id = log.scope_id AND f.source_ref = log.call_id AND f.kind = 'output' ORDER BY f.created_at DESC, f.id DESC LIMIT 1) finding ON true
		WHERE log.scope_id = $1::uuid AND log.call_id = $2 AND log.chat_id = $3::uuid`, replyID, scopedCallID, chatID).Scan(&rec.State, &rec.ToolName, &rec.ArgsDigest, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.DialRecord{}, false, nil
	}
	if err != nil {
		return app.DialRecord{}, false, err
	}
	if raw != nil {
		var cached struct {
			Output                      string
			IsError, Untrusted, Private bool
		}
		if err := json.Unmarshal([]byte(*raw), &cached); err != nil {
			return app.DialRecord{}, false, err
		}
		rec.Output = &agentloop.ToolResult{Output: cached.Output, IsError: cached.IsError, Untrusted: cached.Untrusted, Private: cached.Private}
	}
	if err := tx.Commit(ctx); err != nil {
		return app.DialRecord{}, false, err
	}
	return rec, true, nil
}

// CommitRound stores one round: its turns, the run's history and its costs,
// and the line when the round ends the reply. A hold is refused before any
// write. The write runs on a context that outlives the reply's own.
func (s Store) CommitRound(ctx context.Context, access app.Access, claim app.Claim, rc app.RoundCommit) error {
	if rc.End != app.RoundHold && rc.End != app.RoundFailed && (rc.Turn.Hold != nil || rc.Turn.Status == agentloop.TurnWaitingApproval) {
		return app.ErrHold
	}
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChat(ctx, tx, claim.Job.ChatID); err != nil {
		return err
	}
	if err := fenceTx(ctx, tx, claim); err != nil {
		return err
	}
	if err := InsertTurnRows(ctx, tx, rc.Turn); err != nil {
		return err
	}
	if rc.Turn.Exposure.Tainted || rc.Turn.Exposure.PrivateRead {
		if _, err := tx.Exec(ctx, `SELECT chat.advance_chat_exposure($1::uuid, $2, $3)`,
			claim.Job.ChatID, rc.Turn.Exposure.Tainted, rc.Turn.Exposure.PrivateRead); err != nil {
			return fmt.Errorf("chat: exposure: %w", err)
		}
	}
	if rc.Summary != nil && rc.Summary.UpToSeq > 0 {
		if _, err := tx.Exec(ctx, `SELECT chat.advance_chat_summary($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6)`,
			claim.Job.ChatID, claim.Job.ReplyID, claim.Token, rc.Summary.Text, rc.Summary.UpToLineID, rc.Summary.UpToSeq); err != nil {
			return fmt.Errorf("chat: advance summary: %w", err)
		}
	}
	history := rc.Turn.History
	if history == nil {
		history = []agentloop.Message{}
	}
	rawHistory, err := json.Marshal(history)
	if err != nil {
		return err
	}
	// The context is the size of the round's own model call alone, never the
	// summary call's or an earlier round's.
	var roundContextTokens *int
	if rc.Turn.UsageArrived {
		size := rc.Turn.InputTokens + rc.Turn.CacheReadTokens + rc.Turn.CacheWriteTokens + rc.Turn.OutputTokens
		roundContextTokens = &size
	}
	// The round's usage and cost are the summary call's, when there is one,
	// and the round's own. Any unknown cost makes the round's unknown.
	in, out := rc.Turn.InputTokens, rc.Turn.OutputTokens
	cacheRead, cacheWrite, reasoning := rc.Turn.CacheReadTokens, rc.Turn.CacheWriteTokens, rc.Turn.ReasoningTokens
	arrived, estimated := rc.Turn.UsageArrived, rc.Turn.Estimated
	roundCost := int64(0)
	roundCostKnown := rc.Turn.ReportedCostMicroUSD != nil
	if rc.Turn.ReportedCostMicroUSD != nil {
		roundCost += *rc.Turn.ReportedCostMicroUSD
	}
	source := priceSource(rc.Turn.PriceSource)
	if sum := rc.Summary; sum != nil {
		in, out = in+sum.InputTokens, out+sum.OutputTokens
		cacheRead, cacheWrite, reasoning = cacheRead+sum.CacheReadTokens, cacheWrite+sum.CacheWriteTokens, reasoning+sum.ReasoningTokens
		arrived = arrived || sum.UsageArrived
		estimated = estimated || sum.Estimated
		if sum.ReportedCostMicroUSD != nil {
			roundCost += *sum.ReportedCostMicroUSD
		} else {
			roundCostKnown = false
		}
		// A not billed reply does not name the source of a summary that cost something.
		if source == "" || (source == "not_billed" && roundCost > 0) {
			source = priceSource(sum.PriceSource)
		}
	}
	roundTokens := in + out + cacheRead + cacheWrite
	if !roundCostKnown {
		source, estimated = "", false
	} else if estimated {
		source = "estimate"
	}
	if _, err := tx.Exec(ctx, `
		UPDATE chat.runs SET round = $2, history = $3::jsonb, tokens = tokens + $4,
		  input_tokens = input_tokens + $5, output_tokens = output_tokens + $6,
		  cache_read = cache_read + $10, cache_write = cache_write + $11, reasoning = reasoning + $12,
		  cost_micro_usd = cost_micro_usd + $7,
		  cost_known = cost_known AND $8, model = $9,
		  usage_arrived = usage_arrived OR $13,
		  estimated = CASE WHEN NOT (cost_known AND $8) THEN false ELSE (estimated OR $14) END,
		  price_source = CASE WHEN NOT (cost_known AND $8) THEN NULL WHEN estimated OR $14 THEN 'estimate'
		    WHEN $15 = '' OR ($15 = 'not_billed' AND cost_micro_usd + $7 > 0) THEN price_source
		    ELSE $15 END,
		  context_window = CASE WHEN $16 > 0 THEN $16 ELSE context_window END,
		  context_tokens = $17
		WHERE id = $1::uuid`, claim.Job.ReplyID, claim.Job.Round, rawHistory,
		roundTokens, in, out, roundCost, roundCostKnown, rc.Turn.Model,
		cacheRead, cacheWrite, reasoning, arrived, estimated, source, rc.Turn.ContextWindow, roundContextTokens); err != nil {
		return fmt.Errorf("chat: commit round: %w", err)
	}
	switch rc.End {
	case app.RoundNext:
		if err := putTailTx(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID, rc.Tail); err != nil {
			return err
		}
		next := claim.Job
		next.Round++
		res, err := s.Enqueuer.InsertTx(ctx, tx, next, nil)
		if err != nil {
			return fmt.Errorf("chat: next round: %w", err)
		}
		if res.UniqueSkippedAsDuplicate {
			return errors.New("chat: next round was not queued")
		}
	case app.RoundDone:
		if err := doneLineTx(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID, rc.Tail); err != nil {
			return err
		}
	case app.RoundFailed:
		rc.Fail.Tail = rc.Tail
		if err := failRunTx(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID, rc.Fail, true); err != nil {
			return err
		}
	case app.RoundHold:
		if err := putTailTx(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID, rc.Tail); err != nil {
			return err
		}
		// The hold row tells every stream of the chat to read it again. It
		// carries nothing: only the author's read has the hold.
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat.deltas (chat_id, line_id, seq, kind, body)
			SELECT $1::uuid, $2::uuid, COALESCE(max(seq), 0) + 1, 'hold', ''
			FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid`, claim.Job.ChatID, claim.Job.ReplyID); err != nil {
			return fmt.Errorf("chat: hold delta: %w", err)
		}
		if rc.Turn.Hold == nil {
			return errors.New("chat: missing hold batch")
		}
		holdID, err := insertHoldTx(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID, access.UserID, rc.Turn.SeqStart, *rc.Turn.Hold)
		if err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Event{Action: audit.AgentToolHeld, Outcome: audit.Success, TargetID: holdID, Changes: audit.Changes{Fields: []string{"tool", "count", "untrusted_origin"}, Values: map[string]audit.Change{"tool": {To: rc.Turn.Hold.Action}, "count": {To: len(rc.Turn.Hold.Calls)}, "untrusted_origin": {To: rc.Turn.Hold.UntrustedOrigin}}}}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE chat.runs SET state = 'waiting', claim = NULL WHERE id = $1::uuid`, claim.Job.ReplyID); err != nil {
			return fmt.Errorf("chat: wait run: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// Finish stores the failed line of a reply whose round did not commit, and
// deletes the reply's deltas in one transaction.
func (s Store) Finish(ctx context.Context, access app.Access, claim app.Claim, end app.ReplyEnd) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChat(ctx, tx, claim.Job.ChatID); err != nil {
		return err
	}
	if err := fenceTx(ctx, tx, claim); err != nil {
		return err
	}
	if err := failRunTx(ctx, tx, claim.Job.ChatID, claim.Job.ReplyID, end, false); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Stop stores partial reply text and fences the active worker in one transaction.
func (s Store) Stop(ctx context.Context, access app.Access, chatID string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChat(ctx, tx, chatID); err != nil {
		return err
	}
	var runID, prev string
	err = tx.QueryRow(ctx, `SELECT id::text, state FROM chat.runs WHERE chat_id = $1::uuid AND state IN ('running', 'waiting') FOR UPDATE`, chatID).Scan(&runID, &prev)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return fmt.Errorf("chat: stop run: %w", err)
	}
	text, err := replyTextTx(ctx, tx, chatID, runID, app.Pending{})
	if err != nil {
		return err
	}
	text, citations, err := verifyReplyCitationsTx(ctx, tx, chatID, runID, text)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO chat.lines (id, chat_id, seq, role, body, model, tokens, `+lineUsageColumns+`, duration_ms, status, reply_to, citations)
		SELECT run.id, run.chat_id, (SELECT COALESCE(max(seq), 0) + 1 FROM chat.lines WHERE chat_id = run.chat_id),
		       'assistant', left($2, 64000), CASE WHEN run.model <> '' THEN run.model ELSE 'stopped' END, run.tokens,
		       `+runUsage("true")+`,
		       GREATEST(0, (EXTRACT(EPOCH FROM (now() - run.created_at)) * 1000)::bigint), 'stopped', run.line_id, NULLIF($3, '')::jsonb
		FROM chat.runs AS run WHERE run.id = $1::uuid`, runID, text, citations); err != nil {
		return writeErr(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid`, chatID, runID); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT chat.close_waiting_run($1::uuid, 'stopped', NULL)`, chatID).Scan(new(any)); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.ChatStop, Outcome: audit.Success, TargetID: runID, Changes: audit.Changes{Fields: []string{"status"}, Values: map[string]audit.Change{"status": {From: prev, To: domain.StatusStopped}}}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s Store) ApproveHold(ctx context.Context, access app.Access, chatID, holdID string, allowForChat bool) error {
	return s.decideHold(ctx, access, chatID, holdID, true, allowForChat)
}

func (s Store) DenyHold(ctx context.Context, access app.Access, chatID, holdID string) error {
	return s.decideHold(ctx, access, chatID, holdID, false, false)
}

func (s Store) decideHold(ctx context.Context, access app.Access, chatID, holdID string, approve, allowForChat bool) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var visible, found bool
	var holdUser, holdState string
	if err := tx.QueryRow(ctx, `SELECT chat_visible, hold_found, COALESCE(hold_user_id::text, ''), COALESCE(hold_state, '') FROM chat.hold_status($1::uuid, $2::uuid)`, chatID, holdID).Scan(&visible, &found, &holdUser, &holdState); err != nil {
		return fmt.Errorf("chat: hold status: %w", err)
	}
	if !visible {
		return app.ErrGone
	}
	if !found {
		return app.ErrNoHold
	}
	if holdUser != access.UserID {
		return app.ErrAccess
	}
	if err := lockChat(ctx, tx, chatID); err != nil {
		return err
	}
	var tainted bool
	if err := tx.QueryRow(ctx, `SELECT tainted FROM chat.chats WHERE id = $1::uuid`, chatID).Scan(&tainted); err != nil {
		return err
	}
	var lineID string
	var calls [][]byte
	err = tx.QueryRow(ctx, `SELECT COALESCE(line_id::text, ''), state, calls FROM chat.holds WHERE id = $1::uuid AND chat_id = $2::uuid FOR UPDATE`, holdID, chatID).Scan(&lineID, &holdState, &calls)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrNoHold
	}
	if err != nil {
		return err
	}
	if holdState != "pending" {
		return app.ErrHoldDecided
	}
	var round int
	var runLineID, agentID string
	err = tx.QueryRow(ctx, `SELECT round, line_id::text, COALESCE(agent_id::text, '') FROM chat.runs WHERE id = $1::uuid AND chat_id = $2::uuid AND state = 'waiting' FOR UPDATE`, lineID, chatID).Scan(&round, &runLineID, &agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrHoldDecided
	}
	if err != nil {
		return err
	}
	state := "denied"
	if approve {
		state = "approved"
	}
	if _, err := tx.Exec(ctx, `UPDATE chat.holds SET state = $2, decided_at = now() WHERE id = $1::uuid`, holdID, state); err != nil {
		return err
	}
	if approve && allowForChat && !tainted {
		for _, raw := range calls {
			var call agentloop.HeldCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return err
			}
			if app.CanAllowForChat(call.ToolName, call.Op, false) {
				if err := allowToolForChatTx(ctx, tx, chatID, access.UserID, call.ToolName); err != nil {
					return err
				}
			}
		}
	}
	var route, pinAccount, pinModel string
	var routePicked bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(route, ''), route IS NOT NULL, COALESCE(pin_account_id::text, ''), COALESCE(pin_model, '') FROM chat.lines WHERE id = $1::uuid AND chat_id = $2::uuid`, runLineID, chatID).Scan(&route, &routePicked, &pinAccount, &pinModel); err != nil {
		return err
	}
	if route == "" {
		route = s.ReplyRoute
	}
	if _, err := tx.Exec(ctx, `UPDATE chat.runs SET state = 'running', created_at = now() WHERE id = $1::uuid`, lineID); err != nil {
		return err
	}
	job := app.ReplyJobArgs{ChatID: chatID, LineID: runLineID, ReplyID: lineID, Round: round + 1, UserID: access.UserID, Route: route, RoutePicked: routePicked, PinAccount: pinAccount, PinModel: pinModel, AgentID: agentID, ResumedHoldID: holdID}
	if s.Enqueuer == nil {
		return errors.New("chat: no reply enqueuer")
	}
	res, err := s.Enqueuer.InsertTx(ctx, tx, job, nil)
	if err != nil {
		return fmt.Errorf("chat: resume hold: %w", err)
	}
	if res.UniqueSkippedAsDuplicate {
		return errors.New("chat: resumed round was not queued")
	}
	action := audit.ChatHoldDeny
	fields := []string{"state"}
	values := map[string]audit.Change{"state": {To: state}}
	if approve {
		action = audit.ChatHoldApprove
		fields = append(fields, "allow_for_chat")
		values["allow_for_chat"] = audit.Change{To: allowForChat && !tainted}
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: action, Outcome: audit.Success, TargetID: holdID, Changes: audit.Changes{Fields: fields, Values: values}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// putTailTx stores the one tail of text a round never flushed as a delta,
// unless it is already there, so the reply's body is read in seq order.
func putTailTx(ctx context.Context, tx pgx.Tx, chatID, runID string, tail app.Pending) error {
	if tail.Text == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO chat.deltas (chat_id, line_id, seq, kind, body)
		VALUES ($1::uuid, $2::uuid, $3, 'text', $4)
		ON CONFLICT (line_id, seq) DO NOTHING`, chatID, runID, tail.Seq, tail.Text); err != nil {
		return fmt.Errorf("chat: tail: %w", err)
	}
	return nil
}

// replyTextTx is the body of a reply, persisted deltas plus the one tail, each
// part exactly once.
func replyTextTx(ctx context.Context, tx pgx.Tx, chatID, runID string, tail app.Pending) (string, error) {
	var text string
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(string_agg(body, '' ORDER BY seq), '')
		       || CASE WHEN $3 <> '' AND NOT EXISTS (
		            SELECT 1 FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid AND seq = $4)
		          THEN $3 ELSE '' END
		FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid AND kind = 'text'`,
		chatID, runID, tail.Text, tail.Seq).Scan(&text)
	if err != nil {
		return "", fmt.Errorf("chat: reply text: %w", err)
	}
	return text, nil
}

// lineUsageColumns are the chat.lines columns runUsage fills.
const lineUsageColumns = `input_tokens, output_tokens, cache_read, cache_write, reasoning,
	cost_micro_usd, price_source, estimated, context_window, context_tokens`

// runUsage is the usage, cost, window and context of a chat.runs row named run, as a
// line stores them: the token counts only when usage arrived, the cost facts
// only when the cost is known and keepCost, an SQL boolean, holds.
func runUsage(keepCost string) string {
	known := `(` + keepCost + ` AND run.cost_known)`
	return `CASE WHEN run.usage_arrived THEN run.input_tokens END, CASE WHEN run.usage_arrived THEN run.output_tokens END,
	       CASE WHEN run.usage_arrived THEN run.cache_read END, CASE WHEN run.usage_arrived THEN run.cache_write END,
	       CASE WHEN run.usage_arrived THEN run.reasoning END,
	       CASE WHEN ` + known + ` THEN run.cost_micro_usd END, CASE WHEN ` + known + ` THEN run.price_source END,
	       ` + known + ` AND run.estimated, run.context_window, run.context_tokens`
}

// verifyReplyCitationsTx cuts the text of a reply to the longest line and
// keeps only the citations of chunks its run read. citations is the JSON of
// the cited chunks, "" when there are none.
func verifyReplyCitationsTx(ctx context.Context, tx pgx.Tx, chatID, runID, text string) (string, string, error) {
	text = truncateRunes(text, domain.ReplyRunes)
	if text == "" {
		return "", "", nil
	}
	allowed, err := readCitationsTx(ctx, tx, chatID, runID)
	if err != nil {
		return "", "", err
	}
	cleaned, cited := domain.VerifyCitations(text, allowed)
	if len(cited) == 0 {
		return cleaned, "", nil
	}
	raw, err := json.Marshal(cited)
	if err != nil {
		return "", "", err
	}
	return cleaned, string(raw), nil
}

func truncateRunes(text string, runes int) string {
	if utf8.RuneCountInString(text) <= runes {
		return text
	}
	return string([]rune(text)[:runes])
}

// pageFooter ends a retrieve_output page that is not the whole output.
var pageFooter = regexp.MustCompile(`\n\[total_bytes=([0-9]+) next_offset=([0-9]+)\]$`)

// readCitationsTx collects the chunks the run read, keyed by citation id:
// the hits of its search_knowledge results, and of an offloaded result only
// once successful retrieve_output pages of the run covered every byte. It
// reads under the caller's row security, so a turn it cannot see adds nothing.
func readCitationsTx(ctx context.Context, tx pgx.Tx, chatID, runID string) (map[string]domain.Citation, error) {
	rows, err := tx.Query(ctx, `
		SELECT role, body, tool_calls, tool_name, tool_id, is_error, offloaded
		FROM chat.turns
		WHERE chat_id = $1::uuid AND line_id = $2::uuid AND role IN ('assistant', 'tool')
		ORDER BY seq`, chatID, runID)
	if err != nil {
		return nil, fmt.Errorf("chat: read citations: %w", err)
	}
	defer rows.Close()
	allowed := map[string]domain.Citation{}
	retrieves := map[string]string{} // retrieve_output call id -> output id
	pages := map[string][]string{}   // output id -> pages read
	var offloaded []string
	for rows.Next() {
		var role, body, toolName, toolID string
		var toolCalls []byte
		var isError, isOffloaded bool
		if err := rows.Scan(&role, &body, &toolCalls, &toolName, &toolID, &isError, &isOffloaded); err != nil {
			return nil, fmt.Errorf("chat: read citations: %w", err)
		}
		switch {
		case role == "assistant" && toolCalls != nil:
			var calls []agentloop.ToolCall
			if json.Unmarshal(toolCalls, &calls) != nil {
				continue
			}
			for _, call := range calls {
				var args struct {
					ID string `json:"id"`
				}
				if call.Name != "retrieve_output" || json.Unmarshal(call.Arguments, &args) != nil {
					continue
				}
				if id, err := uuid.Parse(args.ID); err == nil {
					retrieves[call.ID] = id.String()
				}
			}
		case role != "tool" || isError:
		case toolName == "search_knowledge" && !isOffloaded:
			addHits(allowed, body)
		case toolName == "search_knowledge":
			ref, ok := strings.CutPrefix(body, "retrieve_output:")
			if id, err := uuid.Parse(ref); ok && err == nil {
				offloaded = append(offloaded, id.String())
			}
		case toolName == "retrieve_output":
			if id, ok := retrieves[toolID]; ok {
				pages[id] = append(pages[id], body)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chat: read citations: %w", err)
	}
	rows.Close()
	for _, id := range offloaded {
		if len(pages[id]) == 0 {
			continue
		}
		var output string
		err := tx.QueryRow(ctx, `
			SELECT body FROM chat.findings
			WHERE id = $1::uuid AND chat_id = $2::uuid AND line_id = $3::uuid
			  AND kind = 'tool_output' AND title = 'search_knowledge'`, id, chatID, runID).Scan(&output)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("chat: read citations: %w", err)
		}
		if outputRead(output, pages[id]) {
			addHits(allowed, output)
		}
	}
	return allowed, nil
}

// outputRead reports whether pages, retrieve_output answers for output,
// together hold every byte of it.
func outputRead(output string, pages []string) bool {
	var read []domain.ByteRange
	for _, page := range pages {
		if page == output {
			return true
		}
		m := pageFooter.FindStringSubmatch(page)
		if m == nil {
			continue
		}
		total, totalErr := strconv.Atoi(m[1])
		end, endErr := strconv.Atoi(m[2])
		text := strings.TrimSuffix(page, m[0])
		start := end - len(text)
		if totalErr != nil || endErr != nil || total != len(output) || start < 0 || end > len(output) || output[start:end] != text {
			continue
		}
		read = append(read, domain.ByteRange{Start: start, End: end})
	}
	return domain.BytesCovered(read, len(output))
}

// addHits adds the well-formed hits of a search_knowledge result. A result
// that does not parse adds nothing, nor does a hit without a revision or seq,
// or with a source id that is not in the canonical spelling.
func addHits(allowed map[string]domain.Citation, body string) {
	var result struct {
		Hits []struct {
			ID        string `json:"id"`
			SourceID  string `json:"source_id"`
			Revision  *int   `json:"revision"`
			Seq       *int   `json:"seq"`
			Title     string `json:"title"`
			Untrusted bool   `json:"untrusted"`
		} `json:"hits"`
	}
	if json.Unmarshal([]byte(body), &result) != nil {
		return
	}
	for _, hit := range result.Hits {
		source, err := uuid.Parse(hit.SourceID)
		// Parse also takes the urn, braced and bare hex spellings.
		if err != nil || !strings.EqualFold(hit.SourceID, source.String()) || hit.Revision == nil || hit.Seq == nil || *hit.Revision < 1 || *hit.Seq < 0 {
			continue
		}
		id := domain.FormatCitationID(source.String(), *hit.Revision, *hit.Seq)
		if !strings.EqualFold(hit.ID, id) {
			continue
		}
		title := hit.Title
		if hit.Untrusted {
			// Display text only: the title never goes back into a prompt.
			if title, err = trustfence.Open(trustfence.TagUntrust, hit.Title); err != nil {
				continue
			}
		}
		allowed[id] = domain.Citation{ID: id, SourceID: source.String(), Revision: *hit.Revision, Seq: *hit.Seq, Title: title}
	}
}

// doneLineTx stores the done line of a reply and ends its run.
func doneLineTx(ctx context.Context, tx pgx.Tx, chatID, runID string, tail app.Pending) error {
	text, err := replyTextTx(ctx, tx, chatID, runID, tail)
	if err != nil {
		return err
	}
	text, citations, err := verifyReplyCitationsTx(ctx, tx, chatID, runID, text)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO chat.lines (id, chat_id, seq, role, body, model, tokens, `+lineUsageColumns+`, duration_ms, status, reply_to, citations)
		SELECT run.id, run.chat_id, (SELECT COALESCE(max(seq), 0) + 1 FROM chat.lines WHERE chat_id = run.chat_id),
		       'assistant', left($2, 64000), run.model, run.tokens,
		       `+runUsage("true")+`,
		       GREATEST(0, (EXTRACT(EPOCH FROM (now() - run.created_at)) * 1000)::bigint), 'done', run.line_id, NULLIF($3, '')::jsonb
		FROM chat.runs AS run WHERE run.id = $1::uuid`, runID, text, citations); err != nil {
		return writeErr(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid`, chatID, runID); err != nil {
		return fmt.Errorf("chat: deltas: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE chat.runs SET state = 'done', claim = NULL, history = NULL, finished_at = now() WHERE id = $1::uuid`, runID); err != nil {
		return fmt.Errorf("chat: finish run: %w", err)
	}
	return nil
}

// failRunTx stores the failed line of a reply and ends its run. keepCost keeps
// the run's cost on the line; a takeover or an uncommitted round leaves it
// unknown.
func failRunTx(ctx context.Context, tx pgx.Tx, chatID, runID string, end app.ReplyEnd, keepCost bool) error {
	text, err := replyTextTx(ctx, tx, chatID, runID, end.Tail)
	if err != nil {
		return err
	}
	text, citations, err := verifyReplyCitationsTx(ctx, tx, chatID, runID, text)
	if err != nil {
		return err
	}
	attempts, err := json.Marshal(append([]domain.Attempt{}, end.Attempts...))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO chat.lines (id, chat_id, seq, role, body, model, tokens, `+lineUsageColumns+`, duration_ms, status, reply_to, attempts, citations)
		SELECT run.id, run.chat_id, (SELECT COALESCE(max(seq), 0) + 1 FROM chat.lines WHERE chat_id = run.chat_id),
		       'assistant', left($2, 64000), $3, run.tokens,
		       `+runUsage("$4")+`,
		       GREATEST(0, (EXTRACT(EPOCH FROM (now() - run.created_at)) * 1000)::bigint), 'failed', run.line_id, $5::jsonb, NULLIF($6, '')::jsonb
		FROM chat.runs AS run WHERE run.id = $1::uuid`, runID, text, end.Model, keepCost, attempts, citations); err != nil {
		return writeErr(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat.deltas WHERE chat_id = $1::uuid AND line_id = $2::uuid`, chatID, runID); err != nil {
		return fmt.Errorf("chat: deltas: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE chat.runs SET state = 'failed', claim = NULL, history = NULL, finished_at = now() WHERE id = $1::uuid`, runID); err != nil {
		return fmt.Errorf("chat: finish run: %w", err)
	}
	return nil
}

// Sweep deletes the deltas that are older than two hours. The service runs it
// on its own schedule, so its event carries the system actor with a service
// credential.
func (s Store) Sweep(ctx context.Context) (int64, error) {
	if s.Pool == nil {
		return 0, fmt.Errorf("chat: no database")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var swept int64
	if err := tx.QueryRow(ctx, `SELECT chat.sweep_deltas()`).Scan(&swept); err != nil {
		return 0, fmt.Errorf("chat: sweep: %w", err)
	}
	// A sweep that deleted nothing changed nothing, so it records nothing.
	if swept == 0 {
		return 0, tx.Commit(ctx)
	}
	if err := audit.Record(audit.WithRunner(ctx, audit.CredentialService), tx, audit.Event{
		Action:  audit.ChatSweep,
		Outcome: audit.Success,
		Changes: audit.Changes{
			Fields: []string{"rows"},
			Values: map[string]audit.Change{"rows": {To: swept}},
		},
	}); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return swept, nil
}

// FailReply stores the failed reply of a run for an author who can no longer
// write the chat, or for a job that could not start, and deletes the reply's
// deltas. why is access or unwritten. It runs without the author's access and
// reports false when the run fenced it out.
func (s Store) FailReply(ctx context.Context, job app.ReplyJobArgs, token, why string) (bool, error) {
	if s.Pool == nil {
		return false, fmt.Errorf("chat: no database")
	}
	var outcome string
	if err := s.Pool.QueryRow(ctx, `SELECT chat.fail_reply($1::uuid, $2, NULLIF($3, '')::uuid, $4)`, job.ReplyID, job.Round, token, why).Scan(&outcome); err != nil {
		return false, fmt.Errorf("chat: fail reply: %w", err)
	}
	switch outcome {
	case "stored":
		return true, nil
	case "fenced":
		return false, nil
	case "none":
		return false, nil
	}
	return false, fmt.Errorf("chat: fail reply: no such reply")
}

// CanWrite reports ErrGone or ErrSay when this person can no longer write to
// the chat, under the access given.
func (s Store) CanWrite(ctx context.Context, access app.Access, chatID string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return lockChat(ctx, tx, chatID)
}

func (s Store) IsPrivate(ctx context.Context, access app.Access, chatID string) (bool, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var private bool
	err = tx.QueryRow(ctx, `SELECT visibility = 'private' AND NOT EXISTS (SELECT 1 FROM identity.shares WHERE object_type = 'chat' AND object_id = chat.chats.id) FROM chat.chats WHERE id = $1::uuid`, chatID).Scan(&private)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, app.ErrGone
	}
	if err != nil {
		return false, err
	}
	return private, tx.Commit(ctx)
}

// Retry asks again for the reply to the latest user line. The assistant line
// may be done, failed, or stopped. An older done reply stays visible until a
// newer done reply to that user line exists. With no picks given (nil) the
// picks stored on the user line are used again; picks given, even all empty,
// replace them as a whole.
func (s Store) Retry(ctx context.Context, access app.Access, chatID, lineID string, given *app.Picks) error {
	if s.Enqueuer == nil || s.ReplyRoute == "" {
		return app.ErrReplies
	}
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockChat(ctx, tx, chatID); err != nil {
		return err
	}
	if err := failStaleRuns(ctx, tx, chatID); err != nil {
		return err
	}
	var role, status string
	var userLine *string
	var seq int
	err = tx.QueryRow(ctx, `
		SELECT role, status, reply_to::text, seq FROM chat.lines
		WHERE id = $1::uuid AND chat_id = $2::uuid`, lineID, chatID).Scan(&role, &status, &userLine, &seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrNoLine
	}
	if err != nil {
		return fmt.Errorf("chat: retry line: %w", err)
	}
	if role != domain.RoleAssistant || userLine == nil ||
		(status != domain.StatusDone && status != domain.StatusFailed && status != domain.StatusStopped) {
		return app.ErrRetry
	}
	var latest bool
	if err := tx.QueryRow(ctx, `
		SELECT seq = (SELECT max(seq) FROM chat.lines WHERE chat_id = $2::uuid AND role = 'user')
		FROM chat.lines WHERE id = $1::uuid AND chat_id = $2::uuid AND role = 'user'`,
		*userLine, chatID).Scan(&latest); err != nil {
		return fmt.Errorf("chat: retry user line: %w", err)
	}
	if !latest {
		return app.ErrRetry
	}
	var answered bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM chat.lines AS later
			WHERE later.chat_id = $1::uuid
			  AND later.reply_to = $2::uuid
			  AND later.status = 'done'
			  AND later.seq > $3
		)`, chatID, *userLine, seq).Scan(&answered); err != nil {
		return fmt.Errorf("chat: retry answered: %w", err)
	}
	if answered {
		return app.ErrRetry
	}
	var picks app.Picks
	if given != nil {
		picks = *given
	} else {
		// Nothing given: the stored picks again. The pin and the agent are the
		// author's own, so anyone else retrying the line gets the route only.
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(route, ''),
			       CASE WHEN author_id = $2::uuid THEN COALESCE(pin_account_id::text, '') ELSE '' END,
			       CASE WHEN author_id = $2::uuid THEN COALESCE(pin_model, '') ELSE '' END,
			       CASE WHEN author_id = $2::uuid THEN COALESCE(agent_id::text, '') ELSE '' END
			FROM chat.lines WHERE id = $1::uuid`, *userLine, access.UserID).Scan(&picks.Route, &picks.PinAccount, &picks.PinModel, &picks.AgentID)
		if err != nil {
			return fmt.Errorf("chat: retry picks: %w", err)
		}
	}
	if err := s.reserveRun(ctx, tx, access, chatID, *userLine, picks); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.ChatRetry,
		Outcome:  audit.Success,
		TargetID: *userLine,
		Changes:  pickChanges(picks),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
