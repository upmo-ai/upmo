package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/memory/app"
	"github.com/upmo-ai/upmo/internal/memory/domain"
)

// Facts is the personal-fact store. One InTx call is one transaction.
type Facts struct {
	Pool *pgxpool.Pool
}

type personTx struct {
	tx     pgx.Tx
	userID string
}

func (f Facts) InTx(ctx context.Context, userID string, fn func(app.Tx) error) error {
	return f.inPersonTx(ctx, userID, func(tx personTx) error {
		return fn(tx)
	})
}

func (f Facts) inPersonTx(ctx context.Context, userID string, fn func(personTx) error) error {
	if f.Pool == nil {
		return fmt.Errorf("memory: no database")
	}
	tx, err := f.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0::bigint))`, userID); err != nil {
		return err
	}
	if err := fn(personTx{tx: tx, userID: userID}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p personTx) Already(ctx context.Context, key app.Key) (bool, error) {
	var done bool
	err := p.tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM memory.extracts
			WHERE user_id = $1::uuid AND source_kind = $2 AND source_id = $3::uuid AND source_seq = $4
		)`, p.userID, key.Kind, key.ID, key.Seq).Scan(&done)
	if err != nil {
		return false, fmt.Errorf("memory: extract seen: %w", err)
	}
	return done, nil
}

func (p personTx) EmbeddingModel(ctx context.Context) (string, error) {
	var model string
	if err := p.tx.QueryRow(ctx, `SELECT model FROM identity.embedding_model()`).Scan(&model); err != nil {
		return "", fmt.Errorf("memory: embedding model: %w", err)
	}
	return model, nil
}

func (p personTx) Recent(ctx context.Context, kind, id string, since time.Time) (int, error) {
	var count int
	err := p.tx.QueryRow(ctx, `
		SELECT count(*)
		FROM memory.extracts
		WHERE user_id = $1::uuid
		  AND source_kind = $2
		  AND source_id = $3::uuid
		  AND created_at > $4`,
		p.userID, kind, id, since).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("memory: recent extracts: %w", err)
	}
	return count, nil
}

func (p personTx) Record(ctx context.Context, key app.Key, at time.Time) error {
	_, err := p.tx.Exec(ctx, `
		INSERT INTO memory.extracts (user_id, source_kind, source_id, source_seq, created_at)
		VALUES ($1::uuid, $2, $3::uuid, $4, $5)`,
		p.userID, key.Kind, key.ID, key.Seq, at)
	if err != nil {
		return fmt.Errorf("memory: extract record: %w", err)
	}
	return nil
}

func (p personTx) Hashes(ctx context.Context) (active, forgotten [][32]byte, err error) {
	rows, err := p.tx.Query(ctx, `
		SELECT claim_hash, invalid_at IS NOT NULL AND superseded_by IS NULL
		FROM memory.facts
		WHERE user_id = $1::uuid`, p.userID)
	if err != nil {
		return nil, nil, fmt.Errorf("memory: hashes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var gone bool
		if err := rows.Scan(&raw, &gone); err != nil {
			return nil, nil, fmt.Errorf("memory: hashes: %w", err)
		}
		if len(raw) != 32 {
			return nil, nil, fmt.Errorf("memory: claim hash length %d", len(raw))
		}
		var hash [32]byte
		copy(hash[:], raw)
		if gone {
			forgotten = append(forgotten, hash)
		} else {
			active = append(active, hash)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("memory: hashes: %w", err)
	}
	return active, forgotten, nil
}

func (p personTx) Subjects(ctx context.Context, source string) (domain.Subject, []domain.Subject, []domain.Subject, error) {
	var me domain.Subject
	me.IdentityID, me.IdentityKind = p.userID, "person"
	if err := p.tx.QueryRow(ctx, `SELECT name FROM identity.users WHERE id = $1::uuid`, p.userID).Scan(&me.Name); err != nil {
		return domain.Subject{}, nil, nil, fmt.Errorf("memory: subject name: %w", err)
	}
	rows, err := p.tx.Query(ctx, `
		SELECT subject.id::text, subject.name, subject.aliases,
		       COALESCE(subject.identity_id::text, ''), COALESCE(subject.identity_kind, ''),
		       COALESCE(array_agg(DISTINCT fact.attribute || CASE WHEN fact.many THEN ' (many)' ELSE ' (single)' END)
		         FILTER (WHERE fact.attribute <> '' AND fact.invalid_at IS NULL), '{}')
		FROM memory.subjects AS subject
		LEFT JOIN memory.facts AS fact
		  ON fact.user_id = subject.user_id AND fact.subject_id = subject.id
		WHERE subject.user_id = $1::uuid
		GROUP BY subject.id
		ORDER BY max(fact.last_confirmed_at) DESC NULLS LAST, subject.id`, p.userID)
	if err != nil {
		return domain.Subject{}, nil, nil, fmt.Errorf("memory: subjects: %w", err)
	}
	defer rows.Close()
	var subjects []domain.Subject
	for rows.Next() {
		var subject domain.Subject
		if err := rows.Scan(&subject.ID, &subject.Name, &subject.Aliases, &subject.IdentityID, &subject.IdentityKind, &subject.Attributes); err != nil {
			return domain.Subject{}, nil, nil, fmt.Errorf("memory: subjects: %w", err)
		}
		if subject.IdentityID == p.userID {
			me.ID, me.Aliases, me.Attributes = subject.ID, subject.Aliases, subject.Attributes
			continue
		}
		subjects = append(subjects, subject)
	}
	if err := rows.Err(); err != nil {
		return domain.Subject{}, nil, nil, fmt.Errorf("memory: subjects: %w", err)
	}
	matching, other := splitSubjects(subjects, source)
	subjects = append(matching, other...)
	if len(subjects) > 30 {
		subjects = subjects[:30]
	}
	if len(me.Attributes) > 100 {
		me.Attributes = me.Attributes[:100]
	}
	left := 100 - len(me.Attributes)
	for i := range subjects {
		if left <= 0 {
			subjects[i].Attributes = nil
			continue
		}
		if len(subjects[i].Attributes) > left {
			subjects[i].Attributes = subjects[i].Attributes[:left]
		}
		left -= len(subjects[i].Attributes)
	}
	listed, err := p.listedSubjects(ctx, source)
	if err != nil {
		return domain.Subject{}, nil, nil, err
	}
	return me, subjects, listed, nil
}

func (p personTx) listedSubjects(ctx context.Context, source string) ([]domain.Subject, error) {
	rows, err := p.tx.Query(ctx, `
		SELECT kind, id::text, name FROM (
		  SELECT 'person' AS kind, id, name FROM identity.users
		  WHERE id <> $1::uuid AND joined_at IS NOT NULL AND disabled_at IS NULL
		  UNION ALL
		  SELECT 'team' AS kind, id, name FROM identity.teams
		) AS listed`, p.userID)
	if err != nil {
		return nil, fmt.Errorf("memory: listed names: %w", err)
	}
	defer rows.Close()
	var listed []domain.Subject
	for rows.Next() {
		var subject domain.Subject
		if err := rows.Scan(&subject.IdentityKind, &subject.IdentityID, &subject.Name); err != nil {
			return nil, fmt.Errorf("memory: listed names: %w", err)
		}
		if countNameWords(subject.Name, source) > 0 {
			listed = append(listed, subject)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory: listed names: %w", err)
	}
	sort.Slice(listed, func(i, j int) bool {
		left, right := countNameWords(listed[i].Name, source), countNameWords(listed[j].Name, source)
		if left != right {
			return left > right
		}
		if listed[i].Name != listed[j].Name {
			return listed[i].Name < listed[j].Name
		}
		return listed[i].IdentityID < listed[j].IdentityID
	})
	if len(listed) > 20 {
		listed = listed[:20]
	}
	return listed, nil
}

func splitSubjects(subjects []domain.Subject, source string) (matching, other []domain.Subject) {
	for _, subject := range subjects {
		if countNameWords(subject.Name, source) > 0 {
			matching = append(matching, subject)
		} else {
			other = append(other, subject)
		}
	}
	return matching, other
}

func countNameWords(name, source string) int {
	words := make(map[string]bool)
	for _, word := range subjectWords(source) {
		if len([]rune(word)) >= 3 {
			words[word] = true
		}
	}
	count := 0
	for _, word := range subjectWords(name) {
		if words[word] {
			count++
		}
	}
	return count
}

func subjectWords(s string) []string {
	return strings.FieldsFunc(domain.SubjectKey(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}

func (p personTx) Confirm(ctx context.Context, hash [32]byte, at time.Time) error {
	_, err := p.tx.Exec(ctx, `
		UPDATE memory.facts
		SET last_confirmed_at = $3
		WHERE user_id = $1::uuid AND claim_hash = $2 AND invalid_at IS NULL`,
		p.userID, hash[:], at)
	if err != nil {
		return fmt.Errorf("memory: confirm: %w", err)
	}
	return nil
}

func (p personTx) ConfirmID(ctx context.Context, id string, at time.Time) error {
	_, err := p.tx.Exec(ctx, `
		UPDATE memory.facts
		SET last_confirmed_at = $3
		WHERE user_id = $1::uuid AND id = $2::uuid AND invalid_at IS NULL`,
		p.userID, id, at)
	if err != nil {
		return fmt.Errorf("memory: confirm: %w", err)
	}
	return nil
}

func (p personTx) Near(ctx context.Context, model string, vector []float32) (string, string, error) {
	return ScanNear(ctx, p.tx, p.userID, model, vector)
}

func (p personTx) Classify(ctx context.Context, fact app.Fact) (string, error) {
	active, err := p.activeHash(ctx, fact.Hash)
	if err != nil {
		return "", err
	}
	if active.id == "" {
		forgotten, err := p.forgottenHash(ctx, fact.Hash)
		if err != nil {
			return "", err
		}
		if forgotten {
			return "drop", nil
		}
		return "embed", nil
	}
	subjectID, err := p.subjectID(ctx, fact.Subject)
	if err != nil {
		return "", err
	}
	if subjectID != "" && active.subjectID == subjectID && active.attribute == fact.Attribute {
		return "reinforce", nil
	}
	if active.subjectID == "" && subjectID != "" {
		current, err := p.current(ctx, subjectID, fact.Attribute)
		if err != nil {
			return "", err
		}
		if current.id != "" && !current.validFrom.After(fact.At) && !active.validFrom.After(fact.At) && !current.many {
			return "embed", nil
		}
	}
	return "reinforce", nil
}

func (p personTx) Add(ctx context.Context, fact app.Fact) (string, error) {
	action, err := p.Classify(ctx, fact)
	if err != nil {
		return "", err
	}
	if action != "embed" {
		if action == "reinforce" {
			if err := p.Confirm(ctx, fact.Hash, fact.At); err != nil {
				return "", err
			}
		}
		return action, nil
	}
	subjectID, existed, err := p.ensureSubject(ctx, fact.Subject)
	if err != nil {
		return "", err
	}
	if existed {
		if err := p.learnAlias(ctx, subjectID, fact.Subject.Name, fact.Mention, fact.Text); err != nil {
			return "", err
		}
	}
	active, err := p.activeHash(ctx, fact.Hash)
	if err != nil {
		return "", err
	}
	current, err := p.current(ctx, subjectID, fact.Attribute)
	if err != nil {
		return "", err
	}
	if active.id != "" {
		if active.subjectID == "" && current.id != "" && !current.many && !active.validFrom.After(fact.At) && !current.validFrom.After(fact.At) {
			return p.replaceBoth(ctx, fact, subjectID, active, current)
		}
		if err := p.Confirm(ctx, fact.Hash, fact.At); err != nil {
			return "", err
		}
		return "reinforce", nil
	}
	forgotten, err := nearest(ctx, p.tx, p.userID, fact.Model, formatHalfvec(fact.Vector), true)
	if err != nil {
		return "", err
	}
	if action, _ := domain.DecideNearDup(forgotten, nil); action == "drop" {
		return "drop", nil
	}
	if current.id != "" {
		fact.Many = current.many
		if current.many {
			return p.insertTool(ctx, fact, subjectID, nil, "tool")
		}
		if fact.At.Before(current.validFrom) {
			return p.insertTool(ctx, fact, subjectID, &current, "tool")
		}
		if err := p.retire(ctx, []string{current.id}, fact.At); err != nil {
			return "", err
		}
		id, err := p.insertToolID(ctx, fact, subjectID, "tool")
		if err != nil {
			return "", err
		}
		if err := p.link(ctx, []string{current.id}, id); err != nil {
			return "", err
		}
		return "insert", nil
	}
	near, id, err := p.Near(ctx, fact.Model, fact.Vector)
	if err != nil {
		return "", err
	}
	if near == "drop" {
		return "drop", nil
	}
	if near == "reinforce" {
		if err := p.ConfirmID(ctx, id, fact.At); err != nil {
			return "", err
		}
		return "reinforce", nil
	}
	return p.insertTool(ctx, fact, subjectID, nil, "tool")
}

type factState struct {
	id        string
	subjectID string
	attribute string
	trust     string
	many      bool
	validFrom time.Time
}

func (p personTx) activeHash(ctx context.Context, hash [32]byte) (factState, error) {
	var fact factState
	err := p.tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(subject_id::text, ''), attribute, trust, valid_from
		FROM memory.facts
		WHERE user_id = $1::uuid AND claim_hash = $2 AND invalid_at IS NULL`, p.userID, hash[:]).
		Scan(&fact.id, &fact.subjectID, &fact.attribute, &fact.trust, &fact.validFrom)
	if errors.Is(err, pgx.ErrNoRows) {
		return factState{}, nil
	}
	if err != nil {
		return factState{}, fmt.Errorf("memory: active hash: %w", err)
	}
	return fact, nil
}

func (p personTx) forgottenHash(ctx context.Context, hash [32]byte) (bool, error) {
	var forgotten bool
	err := p.tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM memory.facts
		WHERE user_id = $1::uuid AND claim_hash = $2 AND invalid_at IS NOT NULL AND superseded_by IS NULL)`, p.userID, hash[:]).Scan(&forgotten)
	if err != nil {
		return false, fmt.Errorf("memory: forgotten hash: %w", err)
	}
	return forgotten, nil
}

func (p personTx) current(ctx context.Context, subjectID, attribute string) (factState, error) {
	var fact factState
	err := p.tx.QueryRow(ctx, `
		SELECT id::text, many, valid_from FROM memory.facts
		WHERE user_id = $1::uuid AND subject_id = $2::uuid AND attribute = $3 AND invalid_at IS NULL
		ORDER BY valid_from DESC, id LIMIT 1`, p.userID, subjectID, attribute).Scan(&fact.id, &fact.many, &fact.validFrom)
	if errors.Is(err, pgx.ErrNoRows) {
		return factState{}, nil
	}
	if err != nil {
		return factState{}, fmt.Errorf("memory: current fact: %w", err)
	}
	return fact, nil
}

func (p personTx) subjectID(ctx context.Context, subject domain.Subject) (string, error) {
	if subject.ID != "" {
		var id string
		err := p.tx.QueryRow(ctx, `SELECT id::text FROM memory.subjects WHERE user_id = $1::uuid AND id = $2::uuid`, p.userID, subject.ID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("memory: subject: %w", err)
		}
		return id, nil
	}
	if subject.IdentityID != "" {
		var id string
		err := p.tx.QueryRow(ctx, `SELECT id::text FROM memory.subjects WHERE user_id = $1::uuid AND identity_id = $2::uuid`, p.userID, subject.IdentityID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("memory: subject: %w", err)
		}
		return id, nil
	}
	var id string
	err := p.tx.QueryRow(ctx, `SELECT id::text FROM memory.subjects WHERE user_id = $1::uuid AND identity_id IS NULL AND lower(name) = lower($2)`, p.userID, subject.Name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("memory: subject: %w", err)
	}
	return id, nil
}

func (p personTx) ensureSubject(ctx context.Context, subject domain.Subject) (string, bool, error) {
	if id, err := p.subjectID(ctx, subject); err != nil || id != "" {
		if err != nil || id == "" || subject.IdentityID == "" {
			return id, id != "", err
		}
		if _, err := p.tx.Exec(ctx, `UPDATE memory.subjects SET name = $3 WHERE user_id = $1::uuid AND id = $2::uuid`, p.userID, id, subject.Name); err != nil {
			return "", false, fmt.Errorf("memory: subject name: %w", err)
		}
		return id, true, nil
	}
	var id string
	err := p.tx.QueryRow(ctx, `
		INSERT INTO memory.subjects (user_id, name, aliases, identity_kind, identity_id, created_at)
		VALUES ($1::uuid, $2, '{}', NULLIF($3, ''), NULLIF($4, '')::uuid, now())
		RETURNING id::text`, p.userID, subject.Name, subject.IdentityKind, subject.IdentityID).Scan(&id)
	if err != nil {
		return "", false, fmt.Errorf("memory: create subject: %w", err)
	}
	return id, false, nil
}

func (p personTx) learnAlias(ctx context.Context, subjectID, name, mention, source string) error {
	alias := domain.SubjectKey(mention)
	if alias == "" || alias == domain.SubjectKey(name) || !strings.Contains(domain.SubjectKey(source), alias) || !sharedLongWord(alias, domain.SubjectKey(name)) {
		return nil
	}
	rows, err := p.tx.Query(ctx, `SELECT id::text, name, aliases FROM memory.subjects WHERE user_id = $1::uuid`, p.userID)
	if err != nil {
		return fmt.Errorf("memory: aliases: %w", err)
	}
	defer rows.Close()
	var aliases []string
	for rows.Next() {
		var id, other string
		var items []string
		if err := rows.Scan(&id, &other, &items); err != nil {
			return fmt.Errorf("memory: aliases: %w", err)
		}
		if id != subjectID && (domain.SubjectKey(other) == alias || containsAlias(items, alias)) {
			return nil
		}
		if id == subjectID {
			aliases = items
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("memory: aliases: %w", err)
	}
	if containsAlias(aliases, alias) || len(aliases) >= 20 {
		return nil
	}
	_, err = p.tx.Exec(ctx, `UPDATE memory.subjects SET aliases = array_append(aliases, $3) WHERE user_id = $1::uuid AND id = $2::uuid`, p.userID, subjectID, alias)
	if err != nil {
		return fmt.Errorf("memory: alias: %w", err)
	}
	return nil
}

func containsAlias(aliases []string, want string) bool {
	for _, alias := range aliases {
		if domain.SubjectKey(alias) == want {
			return true
		}
	}
	return false
}

func sharedLongWord(left, right string) bool {
	words := make(map[string]bool)
	for _, word := range strings.Fields(left) {
		if len([]rune(word)) >= 3 {
			words[word] = true
		}
	}
	for _, word := range strings.Fields(right) {
		if words[word] {
			return true
		}
	}
	return false
}

func (p personTx) replaceBoth(ctx context.Context, fact app.Fact, subjectID string, old, current factState) (string, error) {
	if err := p.retire(ctx, []string{old.id, current.id}, fact.At); err != nil {
		return "", err
	}
	fact.Many = current.many
	trust := "tool"
	if old.trust == "user" {
		trust = "user"
	}
	id, err := p.insertToolID(ctx, fact, subjectID, trust)
	if err != nil {
		return "", err
	}
	if err := p.link(ctx, []string{old.id, current.id}, id); err != nil {
		return "", err
	}
	return "insert", nil
}

func (p personTx) retire(ctx context.Context, ids []string, at time.Time) error {
	tag, err := p.tx.Exec(ctx, `
		UPDATE memory.facts SET invalid_at = $3
		WHERE user_id = $1::uuid AND id = ANY($2::uuid[]) AND invalid_at IS NULL`, p.userID, ids, at)
	if err != nil {
		return fmt.Errorf("memory: retire fact: %w", err)
	}
	if int(tag.RowsAffected()) != len(ids) {
		return app.ErrGone
	}
	return nil
}

func (p personTx) link(ctx context.Context, ids []string, successor string) error {
	_, err := p.tx.Exec(ctx, `
		UPDATE memory.facts SET superseded_by = $3::uuid
		WHERE user_id = $1::uuid AND id = ANY($2::uuid[])`, p.userID, ids, successor)
	if err != nil {
		return fmt.Errorf("memory: link fact: %w", err)
	}
	return nil
}

func (p personTx) insertTool(ctx context.Context, fact app.Fact, subjectID string, late *factState, trust string) (string, error) {
	if late == nil {
		if _, err := p.insertToolID(ctx, fact, subjectID, trust); err != nil {
			return "", err
		}
		return "insert", nil
	}
	var id string
	err := p.tx.QueryRow(ctx, `
		INSERT INTO memory.facts (
			user_id, trust, claim, claim_hash, valid_from, invalid_at, superseded_by, last_confirmed_at,
			embedding, embedding_model, source_kind, source_id, source_seq, created_at, subject_id, attribute, many
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::uuid, $5,
			$8::halfvec(1024), $9, $10, $11::uuid, $12, $5, $13::uuid, $14, $15)
		RETURNING id::text`, p.userID, trust, fact.Claim, fact.Hash[:], fact.At, late.validFrom, late.id,
		formatHalfvec(fact.Vector), fact.Model, fact.Kind, fact.SourceID, fact.Seq, subjectID, fact.Attribute, fact.Many).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("memory: insert late fact: %w", err)
	}
	return "insert", nil
}

func (p personTx) insertToolID(ctx context.Context, fact app.Fact, subjectID, trust string) (string, error) {
	var id string
	err := p.tx.QueryRow(ctx, `
		INSERT INTO memory.facts (
			user_id, trust, claim, claim_hash, valid_from, last_confirmed_at,
			embedding, embedding_model, source_kind, source_id, source_seq, created_at, subject_id, attribute, many
		) VALUES ($1::uuid, $2, $3, $4, $5, $5,
			$6::halfvec(1024), $7, $8, $9::uuid, $10, $5, $11::uuid, $12, $13)
		RETURNING id::text`, p.userID, trust, fact.Claim, fact.Hash[:], fact.At,
		formatHalfvec(fact.Vector), fact.Model, fact.Kind, fact.SourceID, fact.Seq, subjectID, fact.Attribute, fact.Many).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("memory: insert fact: %w", err)
	}
	return id, nil
}
