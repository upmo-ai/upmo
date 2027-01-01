-- +goose Up

CREATE TABLE tasks.templates (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_user_id uuid NOT NULL,
  goal text NOT NULL,
  agent_id uuid NOT NULL,
  budget bigint NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT templates_goal_check CHECK (char_length(goal) BETWEEN 1 AND 200),
  CONSTRAINT templates_budget_check CHECK (budget BETWEEN 1 AND 1000000000)
);

CREATE TABLE tasks.template_steps (
  template_id uuid NOT NULL REFERENCES tasks.templates (id) ON DELETE CASCADE,
  seq int NOT NULL,
  title text NOT NULL,
  PRIMARY KEY (template_id, seq),
  CONSTRAINT template_steps_seq_check CHECK (seq > 0),
  CONSTRAINT template_steps_title_check CHECK (char_length(title) BETWEEN 1 AND 200)
);

CREATE TABLE tasks.template_deliveries (
  template_id uuid NOT NULL REFERENCES tasks.templates (id) ON DELETE CASCADE,
  seq int NOT NULL,
  target text NOT NULL,
  PRIMARY KEY (template_id, seq),
  CONSTRAINT template_deliveries_seq_check CHECK (seq > 0),
  CONSTRAINT template_deliveries_target_check CHECK (char_length(target) BETWEEN 1 AND 200)
);

CREATE TABLE tasks.tasks (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  object_type text NOT NULL DEFAULT 'task',
  owner_user_id uuid NOT NULL,
  visibility text NOT NULL DEFAULT 'private',
  visibility_team_id uuid,
  goal text NOT NULL,
  status text NOT NULL,
  parent_id uuid REFERENCES tasks.tasks (id),
  parent_seen int NOT NULL DEFAULT 0,
  decision_seen uuid,
  budget bigint NOT NULL DEFAULT 0,
  held bigint NOT NULL DEFAULT 0,
  reserved bigint NOT NULL DEFAULT 0,
  spent bigint NOT NULL DEFAULT 0,
  paused boolean NOT NULL DEFAULT false,
  pause_reason text,
  allow text NOT NULL DEFAULT '',
  tainted boolean NOT NULL DEFAULT false,
  private_read boolean NOT NULL DEFAULT false,
  runner_owned boolean NOT NULL DEFAULT false,
  awaiting boolean NOT NULL DEFAULT false,
  claim_token uuid,
  lease_until timestamptz,
  cause text NOT NULL DEFAULT '',
  result jsonb,
  worktree text NOT NULL DEFAULT '',
  automation_id uuid,
  passes boolean NOT NULL DEFAULT false,
  agent_id uuid,
  agent_version int,
  template_id uuid REFERENCES tasks.templates (id) ON DELETE SET NULL,
  source_chat_id uuid,
  up_to_line_id uuid,
  dry_run boolean NOT NULL DEFAULT false,
  flow text NOT NULL DEFAULT 'standard',
  plan_approval text NOT NULL DEFAULT 'risky',
  plan jsonb,
  plan_digest text NOT NULL DEFAULT '',
  stalls int NOT NULL DEFAULT 0,
  failures int NOT NULL DEFAULT 0,
  replanned boolean NOT NULL DEFAULT false,
  last_gap text NOT NULL DEFAULT '',
  open_key uuid,
  open_digest text,
  repo text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT tasks_type_check CHECK (object_type = 'task'),
  CONSTRAINT tasks_goal_check CHECK (char_length(goal) BETWEEN 1 AND 200),
  CONSTRAINT tasks_status_check CHECK (status IN ('Preparing', 'Planning', 'Working', 'Verifying', 'Needs approval', 'Done', 'Failed')),
  CONSTRAINT tasks_visibility_check CHECK (
    (visibility IN ('private', 'everyone') AND visibility_team_id IS NULL)
    OR (visibility = 'team' AND visibility_team_id IS NOT NULL)
  ),
  CONSTRAINT tasks_parent_check CHECK (parent_id IS NULL OR parent_id <> id),
  CONSTRAINT tasks_budget_check CHECK (budget BETWEEN 0 AND 1000000000),
  CONSTRAINT tasks_held_check CHECK (held BETWEEN 0 AND budget),
  CONSTRAINT tasks_reserved_check CHECK (reserved >= 0),
  CONSTRAINT tasks_spent_check CHECK (spent >= 0),
  CONSTRAINT tasks_parent_seen_check CHECK (parent_seen >= 0),
  CONSTRAINT tasks_pause_reason_check CHECK (pause_reason IN ('budget', 'limit', 'ended')),
  CONSTRAINT tasks_paused_reason_pair_check CHECK ((pause_reason IS NULL) = (NOT paused)),
  CONSTRAINT tasks_allow_check CHECK (char_length(allow) <= 400),
  CONSTRAINT tasks_cause_check CHECK (
    cause = '' OR (
      status = 'Failed'
      AND cause IN ('parent_canceled', 'parent_ended', 'canceled', 'access', 'stalled', 'failing', 'review_limit', 'unknown')
    )
  ),
  CONSTRAINT tasks_worktree_check CHECK (char_length(worktree) <= 80),
  CONSTRAINT tasks_agent_version_check CHECK (agent_version IS NULL OR agent_version >= 1),
  CONSTRAINT tasks_flow_check CHECK (flow IN ('light', 'standard', 'full')),
  CONSTRAINT tasks_plan_approval_check CHECK (plan_approval IN ('always', 'risky', 'never')),
  CONSTRAINT tasks_plan_check CHECK (plan IS NULL OR jsonb_typeof(plan) = 'object'),
  CONSTRAINT tasks_plan_digest_check CHECK (plan_digest = '' OR plan_digest ~ '^[0-9a-f]{64}$'),
  CONSTRAINT tasks_stalls_check CHECK (stalls >= 0),
  CONSTRAINT tasks_failures_check CHECK (failures >= 0),
  CONSTRAINT tasks_last_gap_check CHECK (char_length(last_gap) <= 4000),
  CONSTRAINT tasks_open_key_pair_check CHECK ((open_key IS NULL) = (open_digest IS NULL)),
  CONSTRAINT tasks_open_digest_check CHECK (open_digest IS NULL OR open_digest ~ '^[0-9a-f]{64}$'),
  CONSTRAINT tasks_awaiting_check CHECK (NOT awaiting OR (runner_owned AND status = 'Working'))
);

CREATE INDEX tasks_parent_idx ON tasks.tasks (parent_id);

CREATE UNIQUE INDEX tasks_open_key_idx
  ON tasks.tasks (owner_user_id, open_key)
  WHERE open_key IS NOT NULL;

CREATE UNIQUE INDEX tasks_worktree_writer
  ON tasks.tasks (worktree)
  WHERE worktree <> '' AND status NOT IN ('Done', 'Failed');

CREATE TABLE tasks.task_events (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  task_id uuid NOT NULL REFERENCES tasks.tasks (id),
  seq int NOT NULL,
  from_status text NOT NULL,
  to_status text NOT NULL,
  input text NOT NULL,
  actor text NOT NULL,
  at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (task_id, seq),
  CONSTRAINT task_events_seq_check CHECK (seq > 0),
  CONSTRAINT task_events_actor_check CHECK (actor IN ('person', 'planner', 'worker', 'verifier', 'core')),
  CONSTRAINT task_events_edge_check CHECK (
    (input = 'open' AND from_status = '' AND to_status IN ('Preparing', 'Planning', 'Working') AND seq = 1)
    OR (input = 'advance' AND (
      (from_status = 'Preparing' AND to_status = 'Working')
      OR (from_status = 'Planning' AND to_status = 'Working')
      OR (from_status = 'Working' AND to_status = 'Verifying')
    ))
    OR (input = 'plan' AND from_status = 'Preparing' AND to_status = 'Planning')
    OR (input = 'ask_plan' AND from_status = 'Planning' AND to_status = 'Needs approval')
    OR (input = 'rework' AND from_status = 'Verifying' AND to_status = 'Working')
    OR (input = 'replan' AND from_status = 'Working' AND to_status = 'Planning')
    OR (input = 'pause' AND from_status = 'Working' AND to_status = 'Needs approval')
    OR (input = 'hold' AND from_status IN ('Planning', 'Working', 'Verifying') AND to_status = 'Needs approval')
    OR (input = 'resume' AND from_status = 'Needs approval' AND to_status = 'Working')
    OR (input = 'approve' AND from_status = 'Needs approval' AND to_status IN ('Planning', 'Working', 'Verifying'))
    OR (input = 'deny' AND from_status = 'Needs approval' AND to_status IN ('Working', 'Planning', 'Failed'))
    OR (input = 'accept' AND from_status = 'Needs approval' AND to_status = 'Verifying')
    OR (input = 'fail' AND to_status = 'Failed' AND from_status IN ('Preparing', 'Planning', 'Working', 'Verifying', 'Needs approval'))
    OR (input = 'pass' AND from_status = 'Verifying' AND to_status = 'Done')
  )
);

CREATE TABLE tasks.chat_events (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  task_id uuid NOT NULL REFERENCES tasks.tasks (id),
  seq int NOT NULL,
  body text NOT NULL,
  from_parent boolean NOT NULL DEFAULT false,
  at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (task_id, seq),
  CONSTRAINT chat_events_seq_check CHECK (seq > 0),
  CONSTRAINT chat_events_body_check CHECK (char_length(body) BETWEEN 1 AND 4000)
);

CREATE TABLE tasks.checks (
  task_id uuid NOT NULL REFERENCES tasks.tasks (id),
  batch int NOT NULL,
  seq int NOT NULL,
  name text NOT NULL,
  code int NOT NULL,
  unit int NOT NULL DEFAULT 0,
  criterion int NOT NULL DEFAULT 0,
  kind text NOT NULL DEFAULT 'command',
  verdict text NOT NULL DEFAULT 'pass',
  digest text NOT NULL DEFAULT '',
  excerpt text NOT NULL DEFAULT '',
  regressed boolean NOT NULL DEFAULT false,
  model text NOT NULL DEFAULT '' CHECK (char_length(model) <= 200),
  same_model boolean NOT NULL DEFAULT false,
  at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, batch, seq),
  CONSTRAINT checks_batch_check CHECK (batch > 0),
  CONSTRAINT checks_seq_check CHECK (seq > 0),
  CONSTRAINT checks_name_check CHECK (char_length(name) BETWEEN 1 AND 80),
  CONSTRAINT checks_unit_check CHECK (unit >= 0),
  CONSTRAINT checks_criterion_check CHECK (criterion >= 0),
  CONSTRAINT checks_unit_criterion_pair_check CHECK ((unit = 0) = (criterion = 0)),
  CONSTRAINT checks_kind_check CHECK (kind IN ('exists', 'command', 'citation', 'rule')),
  CONSTRAINT checks_verdict_check CHECK (verdict IN ('pass', 'fail', 'unknown')),
  CONSTRAINT checks_excerpt_check CHECK (char_length(excerpt) <= 4000)
);

CREATE TABLE tasks.review_findings (
  task_id uuid NOT NULL REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  seq int NOT NULL,
  unit int NOT NULL,
  criterion int NOT NULL,
  title text NOT NULL,
  detail text NOT NULL DEFAULT '',
  evidence text NOT NULL DEFAULT '',
  blocking boolean NOT NULL DEFAULT true,
  state text NOT NULL DEFAULT 'open',
  round int NOT NULL DEFAULT 1,
  settled_by uuid,
  plan_digest text NOT NULL DEFAULT '',
  at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, seq),
  CONSTRAINT review_findings_seq_check CHECK (seq > 0),
  CONSTRAINT review_findings_unit_check CHECK (unit BETWEEN 1 AND 12),
  CONSTRAINT review_findings_criterion_check CHECK (criterion BETWEEN 1 AND 6),
  CONSTRAINT review_findings_title_check CHECK (char_length(title) BETWEEN 1 AND 200),
  CONSTRAINT review_findings_detail_check CHECK (char_length(detail) <= 4000),
  CONSTRAINT review_findings_evidence_check CHECK (char_length(evidence) <= 4000),
  CONSTRAINT review_findings_state_check CHECK (state IN ('open', 'fixed', 'accepted', 'dismissed')),
  CONSTRAINT review_findings_round_check CHECK (round > 0),
  CONSTRAINT review_findings_settled_check CHECK ((state = 'accepted') = (settled_by IS NOT NULL)),
  CONSTRAINT review_findings_plan_digest_check CHECK (plan_digest = '' OR plan_digest ~ '^[0-9a-f]{64}$')
);

ALTER TABLE tasks.review_findings ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.review_findings FORCE ROW LEVEL SECURITY;

CREATE POLICY review_findings_select ON tasks.review_findings
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY review_findings_owner_insert ON tasks.review_findings
  FOR INSERT
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.review_findings'::regclass))
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY review_findings_owner_update ON tasks.review_findings
  FOR UPDATE
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.review_findings'::regclass))
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.review_findings'::regclass))
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

GRANT SELECT ON tasks.review_findings TO upmo_app;
REVOKE INSERT, UPDATE, DELETE ON tasks.review_findings FROM upmo_app;
GRANT UPDATE (state, settled_by) ON tasks.review_findings TO upmo_app;

-- The owner of a runner task accepts an open finding as itself, while the
-- task is not verifying or finished.
CREATE POLICY review_findings_app_accept ON tasks.review_findings
  FOR UPDATE TO upmo_app
  USING (
    state = 'open'
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.runner_owned
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
        AND task.status IN ('Planning', 'Working', 'Needs approval')
        AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
    )
  )
  WITH CHECK (
    state = 'accepted'
    AND settled_by = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.runner_owned
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
        AND task.status IN ('Planning', 'Working', 'Needs approval')
        AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
    )
  );

-- Every writer gives a new finding its task's plan digest, and no writer
-- changes it. The table owner and a superuser then pass through
-- (fixtures). upmo_app only accepts an open finding as the owner of its
-- runner task. upmo_runner only inserts open findings on its Verifying
-- task, and only moves an open finding to dismissed (Planning), fixed
-- (Verifying) or a later open round (Verifying). Every other writer is refused.
-- +goose StatementBegin
CREATE FUNCTION tasks.guard_review_findings()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
  task_status text;
  caller uuid := NULLIF(pg_catalog.current_setting('upmo.user_id', true), '')::uuid;
BEGIN
  IF TG_OP = 'INSERT' THEN
    NEW.plan_digest := COALESCE((
      SELECT task.plan_digest FROM tasks.tasks AS task WHERE task.id = NEW.task_id), '');
  ELSIF NEW.plan_digest IS DISTINCT FROM OLD.plan_digest THEN
    RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
  END IF;
  IF current_user = pg_catalog.pg_get_userbyid(
       (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.review_findings'::regclass))
     OR (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN
    RETURN NEW;
  END IF;
  IF current_user = 'upmo_app' THEN
    IF TG_OP <> 'UPDATE' THEN
      RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
    END IF;
    SELECT task.status INTO task_status
    FROM tasks.tasks AS task
    WHERE task.id = NEW.task_id
      AND task.runner_owned
      AND task.owner_user_id = caller;
    IF caller IS NULL
       OR OLD.state <> 'open'
       OR NEW.state <> 'accepted'
       OR NEW.settled_by IS DISTINCT FROM caller
       OR NEW.task_id IS DISTINCT FROM OLD.task_id
       OR NEW.seq IS DISTINCT FROM OLD.seq
       OR NEW.unit IS DISTINCT FROM OLD.unit
       OR NEW.criterion IS DISTINCT FROM OLD.criterion
       OR NEW.title IS DISTINCT FROM OLD.title
       OR NEW.detail IS DISTINCT FROM OLD.detail
       OR NEW.evidence IS DISTINCT FROM OLD.evidence
       OR NEW.blocking IS DISTINCT FROM OLD.blocking
       OR NEW.round IS DISTINCT FROM OLD.round
       OR NEW.at IS DISTINCT FROM OLD.at
       OR task_status IS NULL
       OR task_status NOT IN ('Planning', 'Working', 'Needs approval') THEN
      RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
  END IF;
  IF current_user <> 'upmo_runner' THEN
    RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
  END IF;
  SELECT task.status INTO task_status
  FROM tasks.tasks AS task
  WHERE task.id = NEW.task_id
    AND task.runner_owned
    AND task.owner_user_id = NULLIF(pg_catalog.current_setting('upmo.user_id', true), '')::uuid;
  IF TG_OP = 'INSERT' THEN
    IF NEW.state <> 'open' OR NEW.settled_by IS NOT NULL OR task_status IS DISTINCT FROM 'Verifying' THEN
      RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
  END IF;
  IF OLD.state <> 'open'
     OR NEW.task_id IS DISTINCT FROM OLD.task_id
     OR NEW.seq IS DISTINCT FROM OLD.seq
     OR NEW.unit IS DISTINCT FROM OLD.unit
     OR NEW.criterion IS DISTINCT FROM OLD.criterion
     OR NEW.title IS DISTINCT FROM OLD.title
     OR NEW.detail IS DISTINCT FROM OLD.detail
     OR NEW.evidence IS DISTINCT FROM OLD.evidence
     OR NEW.blocking IS DISTINCT FROM OLD.blocking
     OR NEW.settled_by IS DISTINCT FROM OLD.settled_by
     OR NEW.at IS DISTINCT FROM OLD.at THEN
    RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
  END IF;
  IF NOT (
    (NEW.state = 'dismissed' AND task_status = 'Planning' AND NEW.round = OLD.round)
    OR (NEW.state = 'fixed' AND task_status = 'Verifying' AND NEW.round = OLD.round)
    OR (NEW.state = 'open' AND task_status = 'Verifying' AND NEW.round > OLD.round)
  ) THEN
    RAISE EXCEPTION 'tasks: finding' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER review_findings_guard
  BEFORE INSERT OR UPDATE ON tasks.review_findings
  FOR EACH ROW
  EXECUTE FUNCTION tasks.guard_review_findings();

CREATE TABLE tasks.runs (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  task_id uuid NOT NULL REFERENCES tasks.tasks (id),
  state text NOT NULL,
  turn_seq integer NOT NULL DEFAULT 0,
  msg_seq integer NOT NULL DEFAULT 0,
  snoozes integer NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT runs_state_check CHECK (state IN ('queued', 'admitted', 'ended')),
  CONSTRAINT runs_turn_seq_check CHECK (turn_seq >= 0),
  CONSTRAINT runs_msg_seq_check CHECK (msg_seq >= 0),
  CONSTRAINT runs_snoozes_check CHECK (snoozes >= 0)
);

CREATE INDEX runs_task_idx ON tasks.runs (task_id, created_at DESC, id DESC);

CREATE TABLE tasks.run_events (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  run_id uuid NOT NULL REFERENCES tasks.runs (id),
  seq int NOT NULL,
  from_state text NOT NULL,
  to_state text NOT NULL,
  input text NOT NULL,
  at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (run_id, seq),
  CONSTRAINT run_events_seq_check CHECK (seq > 0),
  CONSTRAINT run_events_edge_check CHECK (
    (input = 'admit' AND from_state = '' AND to_state IN ('queued', 'admitted') AND seq = 1)
    OR (input = 'admit' AND from_state = 'queued' AND to_state = 'admitted')
    OR (input = 'end' AND from_state IN ('queued', 'admitted') AND to_state = 'ended')
  )
);

ALTER TABLE tasks.task_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.task_events FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.chat_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.chat_events FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.checks ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.checks FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.runs FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.run_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.run_events FORCE ROW LEVEL SECURITY;

CREATE POLICY task_events_select ON tasks.task_events
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY task_events_insert ON tasks.task_events
  FOR INSERT
  WITH CHECK (
    actor = 'person'
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
    )
  );

CREATE POLICY chat_events_select ON tasks.chat_events
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY chat_events_insert ON tasks.chat_events
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY checks_select ON tasks.checks
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY checks_owner_insert ON tasks.checks
  FOR INSERT
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.checks'::regclass))
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY runs_select ON tasks.runs
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY runs_insert ON tasks.runs
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT task.runner_owned OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ));

CREATE POLICY runs_update ON tasks.runs
  FOR UPDATE
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT task.runner_owned OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT task.runner_owned OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ));

CREATE POLICY run_events_select ON tasks.run_events
  FOR SELECT
  USING (EXISTS (
    SELECT 1
    FROM tasks.runs AS run
    JOIN tasks.tasks AS task ON task.id = run.task_id
    WHERE run.id = run_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY run_events_insert ON tasks.run_events
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1
    FROM tasks.runs AS run
    JOIN tasks.tasks AS task ON task.id = run.task_id
    WHERE run.id = run_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT task.runner_owned OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ));

-- +goose StatementBegin
CREATE FUNCTION tasks.cap_run()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  run_owner uuid;
  admitted_count int;
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.state IS DISTINCT FROM 'admitted' THEN
      RETURN NEW;
    END IF;
  ELSIF NEW.state IS DISTINCT FROM 'admitted' OR OLD.state = 'admitted' THEN
    RETURN NEW;
  END IF;
  IF current_setting('transaction_isolation') <> 'read committed' THEN
    RAISE EXCEPTION 'tasks: isolation';
  END IF;
  SELECT task.owner_user_id
    INTO run_owner
  FROM tasks.tasks AS task
  WHERE task.id = NEW.task_id;
  IF run_owner IS NOT NULL THEN
    PERFORM pg_advisory_xact_lock(hashtextextended('tasks:admit:' || run_owner::text, 0::bigint));
  END IF;
  SELECT count(*)
    INTO admitted_count
  FROM tasks.runs AS run
  JOIN tasks.tasks AS task ON task.id = run.task_id
  WHERE task.owner_user_id = run_owner
    AND run.state = 'admitted'
    AND run.id <> NEW.id;
  IF admitted_count >= 2 THEN
    RAISE EXCEPTION 'tasks: cap';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.release_runs(target uuid, fence boolean)
RETURNS TABLE (run_id uuid, from_state text)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  task_rec record;
  live_run record;
  caller_id uuid;
  caller_allowed boolean;
BEGIN
  IF fence IS NULL OR target IS NULL THEN
    RAISE EXCEPTION 'tasks: slot';
  END IF;
  SELECT task.id, task.status, task.owner_user_id, task.object_type,
         task.visibility, task.visibility_team_id,
         task.claim_token, task.lease_until, task.reserved, task.awaiting,
         task.runner_owned, task.paused, task.pause_reason
    INTO task_rec
  FROM tasks.tasks AS task
  WHERE task.id = target
  FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'tasks: slot';
  END IF;
  -- An awaiting Working task gives up its slot while its subtasks run, and a
  -- runner task paused on its budget or limit once no claim is held.
  IF task_rec.status NOT IN ('Needs approval', 'Done', 'Failed') AND NOT (task_rec.status = 'Working' AND task_rec.awaiting)
     AND NOT COALESCE(task_rec.runner_owned AND task_rec.paused AND task_rec.pause_reason IN ('budget', 'limit')
                      AND task_rec.claim_token IS NULL, false) THEN
    RAISE EXCEPTION 'tasks: slot';
  END IF;
  caller_id := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  caller_allowed := (task_rec.owner_user_id = caller_id) IS TRUE
    OR (identity.may('edit', task_rec.object_type, task_rec.owner_user_id, task_rec.visibility, task_rec.visibility_team_id, task_rec.id) IS TRUE);
  IF NOT COALESCE(caller_allowed, false) THEN
    RAISE EXCEPTION 'tasks: slot';
  END IF;
  FOR live_run IN
    SELECT run.id, run.state
    FROM tasks.runs AS run
    WHERE run.task_id = target
      AND run.state IN ('queued', 'admitted')
    ORDER BY run.created_at, run.id
    FOR UPDATE
  LOOP
    INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
    SELECT live_run.id,
           COALESCE((SELECT MAX(event.seq) FROM tasks.run_events AS event WHERE event.run_id = live_run.id), 0) + 1,
           live_run.state,
           'ended',
           'end';
    UPDATE tasks.runs AS run
    SET state = 'ended'
    WHERE run.id = live_run.id;
    run_id := live_run.id;
    from_state := live_run.state;
    RETURN NEXT;
  END LOOP;
  IF fence AND (task_rec.claim_token IS NOT NULL OR task_rec.lease_until IS NOT NULL OR task_rec.reserved <> 0) THEN
    UPDATE tasks.tasks AS task
    SET claim_token = NULL,
        lease_until = NULL,
        reserved = 0
    WHERE task.id = target;
  END IF;
  RETURN;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION tasks.release_runs(uuid, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.release_runs(uuid, boolean) TO upmo_app;
GRANT EXECUTE ON FUNCTION tasks.release_runs(uuid, boolean) TO upmo_runner;

-- +goose StatementBegin
CREATE FUNCTION tasks.end_task(target uuid)
RETURNS TABLE (run_id uuid, from_state text)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  task_rec record;
  live_run record;
  caller_id uuid;
BEGIN
  IF target IS NULL THEN
    RAISE EXCEPTION 'tasks: end';
  END IF;
  SELECT task.id, task.status, task.runner_owned, task.owner_user_id, task.object_type,
         task.visibility, task.visibility_team_id, task.pause_reason
    INTO task_rec
  FROM tasks.tasks AS task
  WHERE task.id = target
  FOR UPDATE;
  IF NOT COALESCE(FOUND, false) THEN
    RAISE EXCEPTION 'tasks: end';
  END IF;
  IF NOT COALESCE(task_rec.runner_owned, false) THEN
    RAISE EXCEPTION 'tasks: end';
  END IF;
  caller_id := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  IF NOT COALESCE(task_rec.owner_user_id = caller_id, false) THEN
    RAISE EXCEPTION 'tasks: end';
  END IF;
  IF NOT COALESCE(identity.may('edit', task_rec.object_type, task_rec.owner_user_id, task_rec.visibility, task_rec.visibility_team_id, task_rec.id) IS TRUE, false) THEN
    RAISE EXCEPTION 'tasks: end';
  END IF;
  IF NOT COALESCE(task_rec.status IN ('Planning', 'Working', 'Verifying'), false) THEN
    RAISE EXCEPTION 'tasks: end';
  END IF;
  IF task_rec.pause_reason = 'ended' THEN
    RETURN;
  END IF;
  FOR live_run IN
    SELECT run.id, run.state
    FROM tasks.runs AS run
    WHERE run.task_id = target
      AND run.state IN ('queued', 'admitted')
    ORDER BY run.created_at, run.id
    FOR UPDATE
  LOOP
    INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
    SELECT live_run.id,
           COALESCE((SELECT MAX(event.seq) FROM tasks.run_events AS event WHERE event.run_id = live_run.id), 0) + 1,
           live_run.state,
           'ended',
           'end';
    UPDATE tasks.runs AS run
    SET state = 'ended'
    WHERE run.id = live_run.id;
    run_id := live_run.id;
    from_state := live_run.state;
    RETURN NEXT;
  END LOOP;
  UPDATE tasks.tasks AS task
  SET paused = true,
      pause_reason = 'ended',
      claim_token = NULL,
      lease_until = NULL,
      reserved = 0,
      updated_at = now()
  WHERE task.id = target;
  RETURN;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION tasks.end_task(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.end_task(uuid) TO upmo_app;

-- spawn_child opens one runner-owned subtask of a live, claimed, runner-owned
-- Working parent from the settled turn. The child copies owner, agent, allow,
-- taint and plan approval from the parent row; limit_child and escrow_child still apply.
-- +goose StatementBegin
CREATE FUNCTION tasks.spawn_child(parent uuid, claim uuid, child_goal text, child_budget bigint)
RETURNS uuid
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  caller uuid;
  parent_rec record;
  parent_found boolean;
  child_id uuid;
  child_run uuid;
BEGIN
  IF parent IS NULL OR claim IS NULL OR child_goal IS NULL OR child_budget IS NULL THEN
    RAISE EXCEPTION 'tasks: spawn';
  END IF;
  caller := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  IF caller IS NULL THEN
    RAISE EXCEPTION 'tasks: spawn';
  END IF;
  PERFORM pg_catalog.set_config('upmo.escrow_probe', parent::text, true);
  SELECT task.owner_user_id, task.runner_owned, task.status, task.paused, task.awaiting,
         task.claim_token, task.agent_id, task.agent_version, task.allow, task.tainted, task.plan_approval
    INTO parent_rec
  FROM tasks.tasks AS task
  WHERE task.id = parent
  FOR UPDATE;
  parent_found := FOUND;
  PERFORM pg_catalog.set_config('upmo.escrow_probe', '', true);
  IF NOT parent_found THEN
    RAISE EXCEPTION 'tasks: spawn';
  END IF;
  IF NOT COALESCE(parent_rec.runner_owned, false)
     OR parent_rec.owner_user_id IS DISTINCT FROM caller
     OR parent_rec.claim_token IS DISTINCT FROM claim
     OR parent_rec.status IS DISTINCT FROM 'Working'
     OR parent_rec.paused
     OR parent_rec.awaiting THEN
    RAISE EXCEPTION 'tasks: spawn';
  END IF;
  child_id := uuidv7();
  INSERT INTO tasks.tasks (id, owner_user_id, visibility, goal, status, parent_id, budget, allow, tainted,
                           runner_owned, agent_id, agent_version, flow, plan_approval)
  VALUES (child_id, parent_rec.owner_user_id, 'private', child_goal, 'Planning', parent, child_budget,
          parent_rec.allow, parent_rec.tainted, true, parent_rec.agent_id, parent_rec.agent_version, 'standard', parent_rec.plan_approval);
  child_run := uuidv7();
  INSERT INTO tasks.runs (id, task_id, state) VALUES (child_run, child_id, 'queued');
  INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
  VALUES (child_run, 1, '', 'queued', 'admit');
  RETURN child_id;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION tasks.spawn_child(uuid, uuid, text, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.spawn_child(uuid, uuid, text, bigint) TO upmo_runner;

-- wake_parents clears awaiting on the caller's own awaiting parents whose
-- subtasks are all Done or Failed, and queues one run for each that is not
-- paused and has none. The task_sweep job that release_escrow enqueues on
-- the last child calls it, then admits. A second call finds nothing.
-- +goose StatementBegin
CREATE FUNCTION tasks.wake_parents()
RETURNS SETOF uuid
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  caller uuid;
  parent_rec record;
  parent_run uuid;
BEGIN
  caller := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  IF caller IS NULL THEN
    RAISE EXCEPTION 'tasks: wake';
  END IF;
  FOR parent_rec IN
    SELECT task.id, task.paused
    FROM tasks.tasks AS task
    WHERE task.owner_user_id = caller
      AND task.runner_owned
      AND task.awaiting
      AND task.status = 'Working'
      AND NOT EXISTS (
        SELECT 1 FROM tasks.tasks AS child
        WHERE child.parent_id = task.id
          AND child.status NOT IN ('Done', 'Failed')
      )
    ORDER BY task.id
    FOR UPDATE OF task
  LOOP
    UPDATE tasks.tasks AS task
    SET awaiting = false,
        updated_at = now()
    WHERE task.id = parent_rec.id;
    IF NOT parent_rec.paused AND NOT EXISTS (
      SELECT 1 FROM tasks.runs AS run
      WHERE run.task_id = parent_rec.id
        AND run.state IN ('queued', 'admitted')
    ) THEN
      parent_run := uuidv7();
      INSERT INTO tasks.runs (id, task_id, state) VALUES (parent_run, parent_rec.id, 'queued');
      INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
      VALUES (parent_run, 1, '', 'queued', 'admit');
    END IF;
    RETURN NEXT parent_rec.id;
  END LOOP;
  RETURN;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION tasks.wake_parents() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.wake_parents() TO upmo_runner;

-- +goose StatementBegin
CREATE FUNCTION tasks.run_slot_check()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  target_id uuid;
  task_status text;
  task_runner_owned boolean;
  task_claim_token uuid;
  task_awaiting boolean;
  task_paused boolean;
  live_runs int;
BEGIN
  IF current_setting('transaction_isolation') <> 'read committed' THEN
    RAISE EXCEPTION 'tasks: isolation';
  END IF;
  IF TG_TABLE_NAME = 'tasks' THEN
    target_id := NEW.id;
  ELSE
    target_id := NEW.task_id;
  END IF;
  SELECT task.status, task.runner_owned, task.claim_token, task.awaiting, task.paused
    INTO task_status, task_runner_owned, task_claim_token, task_awaiting, task_paused
  FROM tasks.tasks AS task
  WHERE task.id = target_id
  FOR NO KEY UPDATE;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;
  SELECT count(*)
    INTO live_runs
  FROM tasks.runs AS run
  WHERE run.task_id = target_id
    AND run.state IN ('queued', 'admitted');
  IF (task_status IN ('Needs approval', 'Done', 'Failed') OR task_awaiting) AND live_runs > 0 THEN
    RAISE EXCEPTION 'tasks: slot';
  END IF;
  IF TG_TABLE_NAME = 'tasks' THEN
    IF task_runner_owned
       AND OLD.status IN ('Needs approval', 'Done', 'Failed')
       AND task_status IN ('Planning', 'Working', 'Verifying')
       AND live_runs <> 1 THEN
      RAISE EXCEPTION 'tasks: slot';
    END IF;
    -- An awaiting task unpauses without a run; wake_parents queues it.
    IF task_runner_owned
       AND OLD.paused AND NOT NEW.paused
       AND NOT task_awaiting
       AND task_status IN ('Planning', 'Working', 'Verifying')
       AND live_runs <> 1 THEN
      RAISE EXCEPTION 'tasks: slot';
    END IF;
    IF task_runner_owned
       AND OLD.awaiting AND NOT task_awaiting
       AND NOT task_paused
       AND task_status IN ('Planning', 'Working', 'Verifying')
       AND live_runs <> 1 THEN
      RAISE EXCEPTION 'tasks: slot';
    END IF;
  ELSIF TG_TABLE_NAME = 'runs' AND TG_OP = 'UPDATE' THEN
    IF task_runner_owned
       AND NEW.state = 'ended'
       AND OLD.state IS DISTINCT FROM 'ended'
       AND task_claim_token IS NOT NULL THEN
      RAISE EXCEPTION 'tasks: slot';
    END IF;
  END IF;
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.run_born()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.state NOT IN ('queued', 'admitted') THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM tasks.run_events AS event
    WHERE event.run_id = NEW.id
      AND event.input = 'admit'
      AND event.from_state = ''
      AND event.to_state = NEW.state
      AND event.seq = 1
  ) THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.run_follow()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
  prev text;
  nxt text;
BEGIN
  IF NEW.state IS NOT DISTINCT FROM OLD.state THEN
    RETURN NEW;
  END IF;
  SELECT event.from_state, event.to_state
    INTO prev, nxt
  FROM tasks.run_events AS event
  WHERE event.run_id = NEW.id
  ORDER BY event.seq DESC
  LIMIT 1;
  IF prev IS DISTINCT FROM OLD.state OR nxt IS DISTINCT FROM NEW.state THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.born()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.status NOT IN ('Preparing', 'Planning', 'Working') THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM tasks.task_events AS event
    WHERE event.task_id = NEW.id
      AND event.input = 'open'
      AND event.from_status = ''
      AND event.to_status = NEW.status
      AND event.seq = 1
  ) THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.runner_born()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
  run_count int;
  bad_count int;
BEGIN
  IF NOT NEW.runner_owned THEN
    RETURN NEW;
  END IF;
  SELECT count(*), count(*) FILTER (WHERE state NOT IN ('queued', 'admitted'))
    INTO run_count, bad_count
  FROM tasks.runs
  WHERE task_id = NEW.id;
  IF run_count <> 1 OR bad_count <> 0 THEN
    RAISE EXCEPTION 'tasks: runner open';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.follow()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
  prev text;
  nxt text;
  latest_batch int;
  unit_rec record;
  crit_rec record;
  unit_num int;
  crit_num int;
  latest_verdict text;
  latest_code int;
  latest_digest text;
  result_json text;
  result_digest text;
  evt_input text;
  has_criteria boolean := false;
  criterion_space CONSTANT text := U&'\0009\000A\000B\000C\000D\0020\0085\00A0';
BEGIN
  IF NEW.status IS NOT DISTINCT FROM 'Done' AND NEW.passes IS DISTINCT FROM true THEN
    RAISE EXCEPTION 'tasks: evidence';
  END IF;
  IF NEW.runner_owned AND NEW.status = 'Done' AND NEW.result IS NULL THEN
    RAISE EXCEPTION 'tasks: evidence';
  END IF;
  IF NEW.status = 'Working' AND OLD.status = 'Verifying' AND NEW.passes IS DISTINCT FROM false THEN
    RAISE EXCEPTION 'tasks: evidence';
  END IF;
  IF NEW.passes IS NOT DISTINCT FROM true AND (
    OLD.passes IS DISTINCT FROM true
    OR NEW.status IS NOT DISTINCT FROM 'Done'
    OR NEW.plan IS DISTINCT FROM OLD.plan
  ) THEN
    IF NEW.plan IS NULL THEN
      SELECT MAX(check_row.batch)
        INTO latest_batch
      FROM tasks.checks AS check_row
      WHERE check_row.task_id = NEW.id;
      IF latest_batch IS NULL OR EXISTS (
        SELECT 1
        FROM tasks.checks AS check_row
        WHERE check_row.task_id = NEW.id
          AND check_row.batch = latest_batch
          AND (check_row.code <> 0 OR check_row.verdict <> 'pass')
      ) THEN
        RAISE EXCEPTION 'tasks: evidence';
      END IF;
    ELSE
      IF jsonb_typeof(NEW.plan->'units') IS DISTINCT FROM 'array'
         OR jsonb_array_length(NEW.plan->'units') < 1 THEN
        RAISE EXCEPTION 'tasks: evidence';
      END IF;
      IF NEW.runner_owned AND NEW.result IS NOT NULL THEN
        -- Match Go's json.Marshal field order and string escaping for domain.Result.
        result_json := '{"summary":' || to_json(NEW.result->>'summary')::text ||
                       ',"detail":' || to_json(NEW.result->>'detail')::text || '}';
        result_json := replace(replace(replace(result_json, '&', E'\\u0026'), '<', E'\\u003c'), '>', E'\\u003e');
        result_json := replace(replace(result_json, chr(8232), E'\\u2028'), chr(8233), E'\\u2029');
        result_digest := encode(sha256(convert_to(result_json, 'UTF8')), 'hex');
      END IF;
      FOR unit_rec IN
        SELECT value AS unit_obj, ordinality::int AS u_idx
        FROM jsonb_array_elements(NEW.plan->'units') WITH ORDINALITY
      LOOP
        IF jsonb_typeof(unit_rec.unit_obj->'criteria') IS DISTINCT FROM 'array'
           OR jsonb_array_length(unit_rec.unit_obj->'criteria') < 1 THEN
          RAISE EXCEPTION 'tasks: evidence';
        END IF;
        unit_num := COALESCE((unit_rec.unit_obj->>'unit')::int, unit_rec.u_idx);
        FOR crit_rec IN
          SELECT value AS crit_obj, ordinality::int AS c_idx
          FROM jsonb_array_elements(unit_rec.unit_obj->'criteria') WITH ORDINALITY
        LOOP
          has_criteria := true;
          crit_num := COALESCE((crit_rec.crit_obj->>'criterion')::int, crit_rec.c_idx);
          IF EXISTS (
            SELECT 1 FROM tasks.review_findings AS rf
            WHERE rf.task_id = NEW.id
              AND rf.unit = unit_num
              AND rf.criterion = crit_num
              AND rf.blocking
              AND rf.state = 'open'
          ) THEN
            RAISE EXCEPTION 'tasks: evidence';
          END IF;
          IF NOT EXISTS (
            SELECT 1 FROM tasks.review_findings AS rf
            WHERE rf.task_id = NEW.id
              AND rf.unit = unit_num
              AND rf.criterion = crit_num
              AND rf.state = 'accepted'
              AND rf.plan_digest = NEW.plan_digest
          ) THEN
            SELECT check_row.verdict, check_row.code, check_row.digest
              INTO latest_verdict, latest_code, latest_digest
            FROM tasks.checks AS check_row
            WHERE check_row.task_id = NEW.id
              AND check_row.unit = unit_num
              AND check_row.criterion = crit_num
            ORDER BY check_row.batch DESC, check_row.seq DESC
            LIMIT 1;
            IF latest_verdict IS DISTINCT FROM 'pass'
               OR latest_code IS DISTINCT FROM 0
               OR latest_digest !~ '^[0-9a-f]{64}$'
               OR latest_digest IS DISTINCT FROM COALESCE(crit_rec.crit_obj->>'digest', '')
               OR (result_digest IS NOT NULL AND latest_digest IS DISTINCT FROM encode(sha256(convert_to(
                 (crit_rec.crit_obj->>'kind') || chr(10) || btrim(crit_rec.crit_obj->>'text', criterion_space) || chr(10) ||
                 btrim(COALESCE(crit_rec.crit_obj->>'target', ''), criterion_space) || chr(10) || result_digest, 'UTF8')), 'hex')) THEN
              RAISE EXCEPTION 'tasks: evidence';
            END IF;
          END IF;
        END LOOP;
      END LOOP;
      IF NOT has_criteria THEN
        RAISE EXCEPTION 'tasks: evidence';
      END IF;
    END IF;
  END IF;
  IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
    RETURN NEW;
  END IF;
  SELECT event.from_status, event.to_status, event.input
    INTO prev, nxt, evt_input
  FROM tasks.task_events AS event
  WHERE event.task_id = NEW.id
  ORDER BY event.seq DESC
  LIMIT 1;
  IF evt_input = 'resume' AND EXISTS (
    SELECT 1 FROM tasks.approvals AS approval
    WHERE approval.task_id = NEW.id
      AND approval.state = 'pending'
  ) THEN
    RAISE EXCEPTION 'tasks: approval';
  END IF;
  -- A finding accept leaves a review hold only once neither a pending
  -- approval nor an open blocking finding remains.
  IF evt_input = 'accept' AND (
    EXISTS (
      SELECT 1 FROM tasks.approvals AS approval
      WHERE approval.task_id = NEW.id
        AND approval.state = 'pending'
    )
    OR EXISTS (
      SELECT 1 FROM tasks.review_findings AS rf
      WHERE rf.task_id = NEW.id
        AND rf.state = 'open'
        AND rf.blocking
    )
  ) THEN
    RAISE EXCEPTION 'tasks: approval';
  END IF;
  IF prev IS DISTINCT FROM OLD.status OR nxt IS DISTINCT FROM NEW.status THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.keep_event()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  RAISE EXCEPTION 'tasks: event';
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER tasks_born
  AFTER INSERT ON tasks.tasks
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW
  EXECUTE FUNCTION tasks.born();

CREATE CONSTRAINT TRIGGER tasks_runner_born
  AFTER INSERT ON tasks.tasks
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW
  EXECUTE FUNCTION tasks.runner_born();

CREATE TRIGGER tasks_follow
  AFTER UPDATE ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.follow();

-- +goose StatementBegin
CREATE FUNCTION tasks.open_child_count()
RETURNS int
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
  SELECT count(*)::int
  FROM tasks.tasks
  WHERE parent_id IS NOT NULL
    AND status NOT IN ('Done', 'Failed');
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.open_child_count() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.open_child_count() TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION tasks.limit_child()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
  parent_parent uuid;
  parent_status text;
  siblings int;
  open_children int;
BEGIN
  IF NEW.parent_id IS NULL THEN
    RETURN NEW;
  END IF;
  PERFORM pg_advisory_xact_lock(hashtextextended('tasks:child', 0::bigint));
  SELECT task.parent_id, task.status
    INTO parent_parent, parent_status
  FROM tasks.tasks AS task
  WHERE task.id = NEW.parent_id;
  IF parent_status IS NULL THEN
    RAISE EXCEPTION 'tasks: no such task';
  END IF;
  IF parent_status IN ('Done', 'Failed') THEN
    RAISE EXCEPTION 'tasks: terminal';
  END IF;
  IF parent_parent IS NOT NULL THEN
    RAISE EXCEPTION 'tasks: depth';
  END IF;
  SELECT count(*)::int
    INTO siblings
  FROM tasks.tasks AS task
  WHERE task.parent_id = NEW.parent_id;
  IF siblings >= 5 THEN
    RAISE EXCEPTION 'tasks: fanout';
  END IF;
  open_children := tasks.open_child_count();
  IF open_children >= 6 THEN
    RAISE EXCEPTION 'tasks: ceiling';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_limit_child
  BEFORE INSERT ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.limit_child();

-- +goose StatementBegin
CREATE FUNCTION tasks.keep_parent()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.parent_id IS DISTINCT FROM OLD.parent_id THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_keep_parent
  BEFORE UPDATE OF parent_id ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_parent();

-- +goose StatementBegin
CREATE FUNCTION tasks.keep_result()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
  key text;
  keys int := 0;
  summary text;
  detail text;
  last_input text;
  last_reason text;
BEGIN
  IF TG_OP = 'INSERT' AND NEW.cause <> '' THEN
    RAISE EXCEPTION 'tasks: cause';
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.automation_id IS DISTINCT FROM OLD.automation_id THEN
    RAISE EXCEPTION 'tasks: writer';
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.cause IS DISTINCT FROM OLD.cause THEN
    IF OLD.cause <> ''
       OR NEW.cause NOT IN ('parent_canceled', 'parent_ended', 'canceled', 'access', 'stalled', 'failing', 'review_limit', 'unknown')
       OR NEW.status <> 'Failed' THEN
      RAISE EXCEPTION 'tasks: cause';
    END IF;
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.worktree IS DISTINCT FROM OLD.worktree AND OLD.worktree <> '' THEN
    RAISE EXCEPTION 'tasks: worktree';
  END IF;
  IF TG_OP = 'UPDATE' AND OLD.status = 'Verifying' AND NEW.status = 'Working' THEN
    NEW.passes := false;
  END IF;
  IF TG_OP = 'UPDATE' AND OLD.status = 'Needs approval' AND NEW.status IN ('Working', 'Verifying') THEN
    SELECT event.input INTO last_input
    FROM tasks.task_events AS event
    WHERE event.task_id = NEW.id
    ORDER BY event.seq DESC
    LIMIT 1;
    IF last_input = 'approve' THEN
      SELECT approval.reason INTO last_reason
      FROM tasks.approvals AS approval
      WHERE approval.task_id = NEW.id
        AND approval.state = 'approved'
      ORDER BY approval.decided_at DESC NULLS LAST, approval.created_at DESC, approval.id DESC
      LIMIT 1;
      IF last_reason IN ('stalled', 'failing', 'review_limit', 'unknown') THEN
        NEW.stalls := 0;
        NEW.failures := 0;
        NEW.last_gap := '';
      END IF;
    END IF;
  END IF;
  IF TG_OP = 'INSERT' AND NEW.result IS NOT NULL AND NEW.status NOT IN ('Working', 'Verifying') THEN
    RAISE EXCEPTION 'tasks: result';
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.result IS DISTINCT FROM OLD.result THEN
    IF OLD.status IN ('Done', 'Failed')
       OR NEW.status NOT IN ('Working', 'Verifying')
       OR (NEW.runner_owned AND current_user <> 'upmo_runner')
       OR NEW.result IS NULL THEN
      RAISE EXCEPTION 'tasks: result';
    END IF;
  END IF;
  IF NEW.result IS NULL THEN
    RETURN NEW;
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.result IS NOT DISTINCT FROM OLD.result THEN
    RETURN NEW;
  END IF;
  IF jsonb_typeof(NEW.result) IS DISTINCT FROM 'object' THEN
    RAISE EXCEPTION 'tasks: result';
  END IF;
  FOR key IN SELECT jsonb_object_keys(NEW.result)
  LOOP
    keys := keys + 1;
    IF key NOT IN ('summary', 'detail') THEN
      RAISE EXCEPTION 'tasks: result';
    END IF;
  END LOOP;
  IF keys <> 2
     OR jsonb_typeof(NEW.result->'summary') IS DISTINCT FROM 'string'
     OR jsonb_typeof(NEW.result->'detail') IS DISTINCT FROM 'string' THEN
    RAISE EXCEPTION 'tasks: result';
  END IF;
  summary := NEW.result->>'summary';
  detail := NEW.result->>'detail';
  IF char_length(summary) < 1 OR char_length(summary) > 200 OR char_length(detail) > 32000 THEN
    RAISE EXCEPTION 'tasks: result';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_keep_result
  BEFORE INSERT OR UPDATE ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_result();

-- +goose StatementBegin
CREATE FUNCTION tasks.allow_fits(parent_allow text, child_allow text)
RETURNS boolean
LANGUAGE sql
IMMUTABLE
SET search_path = pg_catalog
AS $$
  SELECT COALESCE(bool_and(
    token = ANY (string_to_array(COALESCE(parent_allow, ''), ','))
  ), true)
  FROM unnest(string_to_array(COALESCE(child_allow, ''), ',')) AS token
  WHERE token <> '';
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION tasks.escrow_child()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  parent_budget bigint;
  parent_held bigint;
  parent_spent bigint;
  parent_allow text;
  parent_tainted boolean;
  parent_paused boolean;
  parent_status text;
BEGIN
  IF NEW.parent_id IS NULL THEN
    RETURN NEW;
  END IF;
  PERFORM pg_catalog.set_config('upmo.escrow_probe', NEW.parent_id::text, true);
  SELECT task.budget, task.held, task.spent, task.allow, task.tainted,
         task.paused, task.status
    INTO parent_budget, parent_held, parent_spent, parent_allow, parent_tainted,
         parent_paused, parent_status
  FROM tasks.tasks AS task
  WHERE task.id = NEW.parent_id
  FOR UPDATE;
  IF parent_budget IS NULL
     OR NEW.budget < 1
     OR parent_paused
     OR parent_status IN ('Done', 'Failed')
     OR parent_spent + parent_held + NEW.budget > parent_budget THEN
    RAISE EXCEPTION 'tasks: budget';
  END IF;
  IF NOT tasks.allow_fits(parent_allow, NEW.allow) THEN
    RAISE EXCEPTION 'tasks: authority';
  END IF;
  IF parent_tainted AND NOT NEW.tainted THEN
    RAISE EXCEPTION 'tasks: taint';
  END IF;
  UPDATE tasks.tasks
  SET held = held + NEW.budget
  WHERE id = NEW.parent_id;
  PERFORM pg_catalog.set_config('upmo.escrow_probe', '', true);
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_escrow_child
  BEFORE INSERT ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.escrow_child();

-- +goose StatementBegin
CREATE FUNCTION tasks.release_escrow()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  parent_awaiting boolean;
  parent_owner uuid;
BEGIN
  IF NEW.parent_id IS NOT NULL
     AND OLD.status NOT IN ('Done', 'Failed')
     AND NEW.status IN ('Done', 'Failed') THEN
    PERFORM pg_catalog.set_config('upmo.escrow_probe', NEW.parent_id::text, true);
    UPDATE tasks.tasks
    SET spent = spent + NEW.spent,
        held = held - NEW.budget,
        paused = paused OR (spent + NEW.spent >= budget)
    WHERE id = NEW.parent_id
    RETURNING awaiting, owner_user_id INTO parent_awaiting, parent_owner;
    -- The last open child of an awaiting parent signals a sweep; the sweep's
    -- wake_parents wakes it under the owner's live access.
    IF COALESCE(parent_awaiting, false) AND NOT EXISTS (
      SELECT 1 FROM tasks.tasks AS sibling
      WHERE sibling.parent_id = NEW.parent_id
        AND sibling.id <> NEW.id
        AND sibling.status NOT IN ('Done', 'Failed')
    ) THEN
      INSERT INTO platform.river_job (args, kind, max_attempts, queue)
      VALUES (jsonb_build_object('user_id', parent_owner::text), 'task_sweep', 25, 'task_run');
      PERFORM pg_notify('platform.river_insert', '{"queue":"task_run"}');
    END IF;
    PERFORM pg_catalog.set_config('upmo.escrow_probe', '', true);
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_release_escrow
  AFTER UPDATE OF status ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.release_escrow();

-- paused_sweep asks for a sweep when a runner task with a live run becomes
-- paused on its budget or limit without a claim, or loses its claim while so
-- paused; the sweep ends the run and frees the slot.
-- +goose StatementBegin
CREATE FUNCTION tasks.paused_sweep()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.runner_owned
     AND NEW.paused
     AND NEW.pause_reason IN ('budget', 'limit')
     AND NEW.claim_token IS NULL
     AND (NOT OLD.paused OR OLD.claim_token IS NOT NULL)
     AND EXISTS (
       SELECT 1 FROM tasks.runs AS run
       WHERE run.task_id = NEW.id
         AND run.state IN ('queued', 'admitted')
     ) THEN
    INSERT INTO platform.river_job (args, kind, max_attempts, queue)
    VALUES (jsonb_build_object('user_id', NEW.owner_user_id::text), 'task_sweep', 25, 'task_run');
    PERFORM pg_notify('platform.river_insert', '{"queue":"task_run"}');
  END IF;
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_paused_sweep
  AFTER UPDATE OF paused, claim_token ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.paused_sweep();

-- +goose StatementBegin
CREATE FUNCTION tasks.clear_terminal_claim()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.runner_owned
     AND OLD.status NOT IN ('Done', 'Failed')
     AND NEW.status IN ('Done', 'Failed') THEN
    NEW.reserved := 0;
    NEW.claim_token := NULL;
    NEW.lease_until := NULL;
    NEW.awaiting := false;
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_clear_terminal_claim
  BEFORE UPDATE OF status ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.clear_terminal_claim();

-- +goose StatementBegin
CREATE FUNCTION tasks.pause_reason_fill()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
  is_owner boolean;
BEGIN
  IF TG_OP = 'INSERT' THEN
    NEW.pause_reason := CASE WHEN NEW.paused THEN 'budget' ELSE NULL END;
    RETURN NEW;
  END IF;
  is_owner := current_user = pg_catalog.pg_get_userbyid(
    (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.tasks'::regclass));
  IF NEW.pause_reason IS DISTINCT FROM OLD.pause_reason AND NOT is_owner THEN
    RAISE EXCEPTION 'tasks: pause';
  END IF;
  IF NEW.paused THEN
    IF NEW.pause_reason IS NOT DISTINCT FROM OLD.pause_reason THEN
      IF current_setting('upmo.pause_reason', true) = 'limit_reached'
         AND current_user = 'upmo_runner'
         AND OLD.pause_reason IS DISTINCT FROM 'ended' THEN
        NEW.pause_reason := 'limit';
      ELSIF NOT OLD.paused THEN
        NEW.pause_reason := 'budget';
      ELSE
        NEW.pause_reason := OLD.pause_reason;
      END IF;
    END IF;
  ELSIF OLD.paused AND NOT NEW.paused THEN
    IF NEW.runner_owned
       AND NEW.owner_user_id IS DISTINCT FROM NULLIF(current_setting('upmo.user_id', true), '')::uuid
       AND NOT is_owner THEN
      RAISE EXCEPTION 'tasks: pause';
    END IF;
    NEW.pause_reason := NULL;
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_pause_reason_fill
  BEFORE INSERT OR UPDATE OF paused, pause_reason ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.pause_reason_fill();

-- +goose StatementBegin
CREATE FUNCTION tasks.budget_notice()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  notice_task uuid;
  prev text;
BEGIN
  IF NEW.pause_reason = 'budget' AND OLD.pause_reason IS DISTINCT FROM 'budget' THEN
    notice_task := COALESCE(NEW.parent_id, NEW.id);
    prev := current_setting('upmo.escrow_probe', true);
    IF prev IS NULL OR prev = '' THEN
      PERFORM pg_catalog.set_config('upmo.escrow_probe', notice_task::text, true);
    END IF;
    PERFORM 1 FROM tasks.tasks AS task
    WHERE task.id = notice_task
    FOR UPDATE;
    INSERT INTO tasks.chat_events (task_id, seq, body)
    SELECT notice_task,
           COALESCE((SELECT MAX(seq) FROM tasks.chat_events WHERE task_id = notice_task), 0) + 1,
           'Budget exhausted.';
    IF prev IS NULL OR prev = '' THEN
      PERFORM pg_catalog.set_config('upmo.escrow_probe', '', true);
    END IF;
  ELSIF NEW.pause_reason = 'ended' AND OLD.pause_reason IS DISTINCT FROM 'ended' THEN
    PERFORM 1 FROM tasks.tasks AS task
    WHERE task.id = NEW.id
    FOR UPDATE;
    INSERT INTO tasks.chat_events (task_id, seq, body)
    SELECT NEW.id,
           COALESCE((SELECT MAX(seq) FROM tasks.chat_events WHERE task_id = NEW.id), 0) + 1,
           'Stopped by the owner.';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_budget_notice
  AFTER UPDATE OF paused, pause_reason ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.budget_notice();

-- +goose StatementBegin
CREATE FUNCTION tasks.keep_grant()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.budget IS DISTINCT FROM OLD.budget THEN
    IF NEW.parent_id IS NOT NULL OR NEW.budget <= OLD.budget THEN
      RAISE EXCEPTION 'tasks: budget';
    END IF;
    IF OLD.status IN ('Done', 'Failed') OR NEW.status IN ('Done', 'Failed') THEN
      RAISE EXCEPTION 'tasks: terminal';
    END IF;
  END IF;
  IF NEW.allow IS DISTINCT FROM OLD.allow THEN
    RAISE EXCEPTION 'tasks: authority';
  END IF;
  IF (OLD.tainted AND NOT NEW.tainted) OR (OLD.private_read AND NOT NEW.private_read) THEN
    RAISE EXCEPTION 'tasks: taint';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_keep_grant
  BEFORE UPDATE ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_grant();

-- +goose StatementBegin
CREATE FUNCTION tasks.spread_taint()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  child_ids text;
BEGIN
  IF NOT NEW.tainted OR (TG_OP = 'UPDATE' AND OLD.tainted) THEN
    RETURN NEW;
  END IF;
  IF NEW.parent_id IS NOT NULL THEN
    PERFORM pg_catalog.set_config('upmo.escrow_probe', NEW.parent_id::text, true);
    UPDATE tasks.tasks
    SET tainted = true
    WHERE id = NEW.parent_id
      AND NOT tainted;
    PERFORM pg_catalog.set_config('upmo.escrow_probe', '', true);
  END IF;
  PERFORM pg_catalog.set_config('upmo.escrow_child_of', NEW.id::text, true);
  SELECT COALESCE(string_agg(child.id::text, ','), '')
    INTO child_ids
  FROM tasks.tasks AS child
  WHERE child.parent_id = NEW.id
    AND NOT child.tainted;
  PERFORM pg_catalog.set_config('upmo.escrow_child_of', '', true);
  IF child_ids <> '' THEN
    PERFORM pg_catalog.set_config('upmo.escrow_probe', child_ids, true);
    UPDATE tasks.tasks
    SET tainted = true
    WHERE id = ANY (string_to_array(child_ids, ',')::uuid[])
      AND NOT tainted;
    PERFORM pg_catalog.set_config('upmo.escrow_probe', '', true);
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_spread_taint
  AFTER INSERT OR UPDATE OF tainted ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.spread_taint();

CREATE TRIGGER task_events_append_only
  BEFORE UPDATE OR DELETE ON tasks.task_events
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_event();

CREATE TRIGGER chat_events_append_only
  BEFORE UPDATE OR DELETE ON tasks.chat_events
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_event();

-- A parent line belongs on a child task only. SECURITY INVOKER, so a task the
-- inserter cannot see also refuses.
-- +goose StatementBegin
CREATE FUNCTION tasks.parent_line()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = NEW.task_id AND task.parent_id IS NOT NULL
  ) THEN
    RAISE EXCEPTION 'tasks: parent line';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER chat_events_parent_line
  BEFORE INSERT ON tasks.chat_events
  FOR EACH ROW
  WHEN (NEW.from_parent)
  EXECUTE FUNCTION tasks.parent_line();

CREATE TRIGGER checks_append_only
  BEFORE UPDATE OR DELETE ON tasks.checks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_event();

CREATE TRIGGER runs_cap
  BEFORE INSERT OR UPDATE ON tasks.runs
  FOR EACH ROW
  EXECUTE FUNCTION tasks.cap_run();

CREATE CONSTRAINT TRIGGER runs_born
  AFTER INSERT ON tasks.runs
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW
  EXECUTE FUNCTION tasks.run_born();

CREATE TRIGGER runs_follow
  AFTER UPDATE OF state ON tasks.runs
  FOR EACH ROW
  EXECUTE FUNCTION tasks.run_follow();

CREATE CONSTRAINT TRIGGER tasks_run_slot
  AFTER UPDATE OF status, paused, awaiting ON tasks.tasks
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW
  WHEN (OLD.status IS DISTINCT FROM NEW.status OR OLD.paused IS DISTINCT FROM NEW.paused OR OLD.awaiting IS DISTINCT FROM NEW.awaiting)
  EXECUTE FUNCTION tasks.run_slot_check();

CREATE CONSTRAINT TRIGGER runs_slot
  AFTER INSERT OR UPDATE OF state ON tasks.runs
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW
  EXECUTE FUNCTION tasks.run_slot_check();

CREATE TRIGGER run_events_append_only
  BEFORE UPDATE OR DELETE ON tasks.run_events
  FOR EACH ROW
  EXECUTE FUNCTION tasks.keep_event();

GRANT SELECT, INSERT ON tasks.task_events TO upmo_app;
GRANT SELECT ON tasks.chat_events TO upmo_app;
GRANT INSERT (task_id, seq, body) ON tasks.chat_events TO upmo_app;
GRANT SELECT ON tasks.checks TO upmo_app;
REVOKE INSERT, UPDATE, DELETE ON tasks.checks FROM upmo_app;
GRANT SELECT (created_at, id, msg_seq, state, task_id, turn_seq) ON tasks.runs TO upmo_app;
GRANT INSERT (id, task_id, state, created_at) ON tasks.runs TO upmo_app;
GRANT UPDATE (state) ON tasks.runs TO upmo_app;
GRANT SELECT, INSERT ON tasks.run_events TO upmo_app;
REVOKE UPDATE, DELETE ON tasks.task_events FROM upmo_app;
REVOKE UPDATE, DELETE ON tasks.chat_events FROM upmo_app;
REVOKE UPDATE, DELETE ON tasks.checks FROM upmo_app;
REVOKE DELETE ON tasks.runs FROM upmo_app;
REVOKE UPDATE, DELETE ON tasks.run_events FROM upmo_app;

SELECT identity.protect('tasks.tasks');
REVOKE UPDATE (
  agent_id, agent_version, template_id, source_chat_id, up_to_line_id, dry_run,
  tainted, private_read, runner_owned, awaiting, claim_token, lease_until, held, reserved, spent,
  pause_reason, passes, flow, plan_approval, plan, plan_digest, stalls, failures, replanned, last_gap,
  open_key, open_digest, repo, parent_seen, decision_seen
) ON tasks.tasks FROM upmo_app;

ALTER TABLE tasks.templates ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.templates FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.template_steps ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.template_steps FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.template_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.template_deliveries FORCE ROW LEVEL SECURITY;

CREATE POLICY templates_select ON tasks.templates
  FOR SELECT
  USING (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY templates_insert ON tasks.templates
  FOR INSERT
  WITH CHECK (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:create' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY templates_update ON tasks.templates
  FOR UPDATE
  USING (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  )
  WITH CHECK (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY templates_delete ON tasks.templates
  FOR DELETE
  USING (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:delete' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY template_steps_select ON tasks.template_steps
  FOR SELECT
  USING (
    'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND EXISTS (
      SELECT 1 FROM tasks.templates AS template
      WHERE template.id = template_id
        AND template.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY template_steps_insert ON tasks.template_steps
  FOR INSERT
  WITH CHECK (
    ('task:create' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
     OR 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
    AND EXISTS (
      SELECT 1 FROM tasks.templates AS template
      WHERE template.id = template_id
        AND template.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY template_steps_delete ON tasks.template_steps
  FOR DELETE
  USING (
    ('task:delete' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
     OR 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
    AND EXISTS (
      SELECT 1 FROM tasks.templates AS template
      WHERE template.id = template_id
        AND template.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY template_deliveries_select ON tasks.template_deliveries
  FOR SELECT
  USING (
    'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND EXISTS (
      SELECT 1 FROM tasks.templates AS template
      WHERE template.id = template_id
        AND template.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY template_deliveries_insert ON tasks.template_deliveries
  FOR INSERT
  WITH CHECK (
    ('task:create' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
     OR 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
    AND EXISTS (
      SELECT 1 FROM tasks.templates AS template
      WHERE template.id = template_id
        AND template.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY template_deliveries_delete ON tasks.template_deliveries
  FOR DELETE
  USING (
    ('task:delete' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
     OR 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
    AND EXISTS (
      SELECT 1 FROM tasks.templates AS template
      WHERE template.id = template_id
        AND template.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

GRANT SELECT, INSERT, DELETE ON tasks.templates TO upmo_app;
GRANT UPDATE (goal, agent_id, budget, updated_at) ON tasks.templates TO upmo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON tasks.template_steps TO upmo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON tasks.template_deliveries TO upmo_app;

CREATE TABLE tasks.automations (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_user_id uuid NOT NULL,
  template_id uuid NOT NULL REFERENCES tasks.templates (id),
  name text NOT NULL,
  kind text NOT NULL,
  spec text NOT NULL,
  time_zone text NOT NULL,
  armed_at timestamptz,
  next_fire_at timestamptz,
  key_hash bytea,
  notify text NOT NULL DEFAULT 'every',
  mode text NOT NULL DEFAULT 'off',
  failures int NOT NULL DEFAULT 0,
  reason text NOT NULL DEFAULT '',
  scheduled_pending boolean NOT NULL DEFAULT false,
  CONSTRAINT automations_name_check CHECK (char_length(name) BETWEEN 1 AND 80),
  CONSTRAINT automations_kind_check CHECK (kind IN ('cron', 'once', 'event', 'webhook', 'channel')),
  CONSTRAINT automations_spec_check CHECK (char_length(spec) BETWEEN 1 AND 200),
  CONSTRAINT automations_zone_check CHECK (char_length(time_zone) BETWEEN 1 AND 64),
  CONSTRAINT automations_key_check CHECK (key_hash IS NULL OR (kind = 'webhook' AND octet_length(key_hash) = 32)),
  CONSTRAINT automations_notify_check CHECK (notify IN ('every', 'report', 'failures')),
  CONSTRAINT automations_mode_check CHECK (mode IN ('on', 'off')),
  CONSTRAINT automations_failures_check CHECK (failures BETWEEN 0 AND 3),
  CONSTRAINT automations_reason_check CHECK (reason IN ('', 'breaker', 'owner_left', 'budget')),
  CONSTRAINT automations_live_check CHECK (mode = 'off' OR reason <> 'owner_left'),
  CONSTRAINT automations_armed_check CHECK ((mode = 'on') = (armed_at IS NOT NULL) AND (mode = 'on' OR next_fire_at IS NULL))
);

CREATE TABLE tasks.automation_fires (
  automation_id uuid NOT NULL REFERENCES tasks.automations (id) ON DELETE CASCADE,
  dedup_key text NOT NULL,
  fired_at timestamptz NOT NULL DEFAULT now(),
  task_id uuid REFERENCES tasks.tasks (id),
  outcome text NOT NULL,
  reason text NOT NULL DEFAULT '',
  PRIMARY KEY (automation_id, dedup_key),
  CONSTRAINT automation_fires_key_check CHECK (char_length(dedup_key) BETWEEN 1 AND 200),
  CONSTRAINT automation_fires_outcome_check CHECK (
    (outcome = 'opened' AND task_id IS NOT NULL AND reason = '')
    OR (outcome IN ('skipped', 'refused') AND task_id IS NULL AND char_length(reason) BETWEEN 1 AND 40)
    OR (outcome = 'pending' AND task_id IS NULL AND reason = 'scheduled')
  )
);

CREATE INDEX automation_fires_automation_fired_at_idx ON tasks.automation_fires (automation_id, fired_at);

-- tasks.automation_opens counts the opened fires of an automation for the
-- daily limit. A reassign deletes the fire history but not this, so the
-- limit holds across owners. It goes with the automation. Only
-- tasks.record_automation_open writes it.
CREATE TABLE tasks.automation_opens (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  automation_id uuid NOT NULL REFERENCES tasks.automations (id) ON DELETE CASCADE,
  opened_at timestamptz NOT NULL
);

CREATE INDEX automation_opens_automation_opened_at_idx ON tasks.automation_opens (automation_id, opened_at);

ALTER TABLE tasks.automation_opens ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.automation_opens FORCE ROW LEVEL SECURITY;

-- +goose StatementBegin
CREATE FUNCTION tasks.record_automation_open()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_opened_at timestamptz;
BEGIN
  IF NEW.outcome <> 'opened' OR (TG_OP = 'UPDATE' AND OLD.outcome = 'opened') THEN
    RETURN NULL;
  END IF;
  v_opened_at := pg_catalog.clock_timestamp();
  PERFORM pg_catalog.set_config('upmo.automation_opens', 'on', true);
  DELETE FROM tasks.automation_opens
  WHERE automation_id = NEW.automation_id
    AND opened_at <= v_opened_at - interval '24 hours';
  INSERT INTO tasks.automation_opens (automation_id, opened_at)
  VALUES (NEW.automation_id, v_opened_at);
  PERFORM pg_catalog.set_config('upmo.automation_opens', '', true);
  RETURN NULL;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION tasks.record_automation_open() FROM PUBLIC;

CREATE TRIGGER automation_fires_record_open
  AFTER INSERT OR UPDATE OF outcome ON tasks.automation_fires
  FOR EACH ROW
  EXECUTE FUNCTION tasks.record_automation_open();

CREATE POLICY automation_opens_owner ON tasks.automation_opens
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_opens'::regclass))
    AND current_setting('upmo.automation_opens', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_opens'::regclass))
    AND current_setting('upmo.automation_opens', true) = 'on'
  );

CREATE POLICY automation_opens_select ON tasks.automation_opens
  FOR SELECT TO upmo_app, upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.automations AS a
    WHERE a.id = automation_id
      AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

GRANT SELECT ON tasks.automation_opens TO upmo_app, upmo_runner;

ALTER TABLE tasks.automations ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.automations FORCE ROW LEVEL SECURITY;
ALTER TABLE tasks.automation_fires ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.automation_fires FORCE ROW LEVEL SECURITY;

CREATE POLICY automations_select ON tasks.automations
  FOR SELECT
  USING (
    'members:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    OR (
      owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
      AND 'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
      AND 'automation:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    )
  );

CREATE POLICY automations_insert ON tasks.automations
  FOR INSERT
  WITH CHECK (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:create' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'automation:create' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY automations_update ON tasks.automations
  FOR UPDATE
  USING (
    (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
      AND 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
      AND 'automation:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
    OR 'members:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  )
  WITH CHECK (
    (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
      AND 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
      AND 'automation:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
    OR 'members:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY automation_fires_select ON tasks.automation_fires
  FOR SELECT
  USING (
    EXISTS (
      SELECT 1 FROM tasks.automations AS automation
      WHERE automation.id = automation_id
        AND automation.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
    AND 'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'automation:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY automation_fires_insert ON tasks.automation_fires
  FOR INSERT
  WITH CHECK (
    EXISTS (
      SELECT 1 FROM tasks.automations AS automation
      WHERE automation.id = automation_id
        AND automation.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
    AND 'task:create' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'automation:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'automation:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

CREATE POLICY tasks_runner_owned_insert ON tasks.tasks
  AS RESTRICTIVE
  FOR INSERT
  TO upmo_app, upmo_runner
  WITH CHECK (
    (NOT runner_owned AND automation_id IS NULL) OR (
      runner_owned
      AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
      AND parent_id IS NULL
      AND agent_id IS NOT NULL
      AND status = 'Planning'
      AND budget >= 1
      AND NOT paused
      AND reserved = 0
      AND held = 0
      AND spent = 0
      AND claim_token IS NULL
      AND lease_until IS NULL
      AND flow = 'standard'
      AND plan IS NULL
      AND plan_digest = ''
      AND NOT passes
      AND stalls = 0
      AND failures = 0
      AND NOT replanned
      AND NOT private_read
      AND template_id IS NULL
      AND source_chat_id IS NULL
      AND (
        (automation_id IS NULL AND open_key IS NOT NULL AND NOT tainted)
        OR (
          automation_id IS NOT NULL
          AND open_key IS NULL
          AND EXISTS (
            SELECT 1 FROM tasks.automations AS a
            WHERE a.id = tasks.automation_id
              AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
              AND a.mode = 'on'
              AND (tasks.tainted OR a.kind IN ('cron', 'once'))
          )
        )
      )
    )
  );

-- +goose StatementBegin
CREATE FUNCTION tasks.automation_template(automation uuid)
RETURNS TABLE (goal text, budget bigint, agent_id uuid)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
  SELECT template.goal, template.budget, template.agent_id
  FROM tasks.templates AS template
  JOIN tasks.automations AS automation_row ON automation_row.template_id = template.id
  WHERE automation_row.id = automation
    AND automation_row.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.automation_template(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.automation_template(uuid) TO upmo_app, upmo_runner;

-- +goose StatementBegin
CREATE FUNCTION tasks.automation_uses(agents uuid[])
RETURNS TABLE (id uuid, goal text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
  SELECT automation_row.id, template.goal
  FROM tasks.automations AS automation_row
  JOIN tasks.templates AS template ON template.id = automation_row.template_id
  WHERE template.agent_id = ANY (agents)
    AND (
      'members:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
      OR (
        automation_row.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
        AND 'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
        AND 'automation:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
      )
    );
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.automation_uses(uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.automation_uses(uuid[]) TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION tasks.own_template()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NOT EXISTS (
    SELECT 1
    FROM tasks.templates
    WHERE id = NEW.template_id
      AND owner_user_id = NEW.owner_user_id
  ) THEN
    RAISE EXCEPTION 'tasks: template';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_own_template
  BEFORE INSERT ON tasks.automations
  FOR EACH ROW
  EXECUTE FUNCTION tasks.own_template();

-- An update checks the template after row security, so a refused update
-- reports row security first.
CREATE TRIGGER tasks_own_template_update
  AFTER UPDATE OF template_id, owner_user_id ON tasks.automations
  FOR EACH ROW
  EXECUTE FUNCTION tasks.own_template();

-- +goose StatementBegin
CREATE FUNCTION tasks.arm_automation()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
  v_on int;
  v_user uuid := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  v_allow text[] := string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',');
  -- tasks.reassign_automation runs as the table owner with this setting on.
  -- An unset setting is NULL, which must read as off, not as unknown.
  v_reassign boolean := current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND current_setting('upmo.automation_reassign', true) IS NOT DISTINCT FROM 'on';
BEGIN
  IF TG_OP = 'UPDATE' AND NOT v_reassign THEN
    -- Only the owner, holding both edit names, changes what an automation does.
    IF (NEW.name, NEW.kind, NEW.spec, NEW.time_zone, NEW.notify, NEW.template_id, NEW.owner_user_id)
        IS DISTINCT FROM (OLD.name, OLD.kind, OLD.spec, OLD.time_zone, OLD.notify, OLD.template_id, OLD.owner_user_id)
      AND (OLD.owner_user_id IS DISTINCT FROM v_user
        OR ('task:edit' = ANY (v_allow)) IS NOT TRUE
        OR ('automation:edit' = ANY (v_allow)) IS NOT TRUE) THEN
      RAISE EXCEPTION 'tasks: automation owner' USING ERRCODE = '42501';
    END IF;
    -- Anyone else may only mark that the owner left.
    IF NEW.reason IS DISTINCT FROM OLD.reason AND NEW.reason <> 'owner_left'
      AND OLD.owner_user_id IS DISTINCT FROM v_user THEN
      RAISE EXCEPTION 'tasks: automation owner' USING ERRCODE = '42501';
    END IF;
  END IF;

  IF TG_OP = 'UPDATE' AND NEW.owner_user_id IS DISTINCT FROM OLD.owner_user_id THEN
    NEW.mode := 'off';
  END IF;
  -- A webhook key never outlives its owner or its webhook.
  IF TG_OP = 'UPDATE' AND (NEW.owner_user_id IS DISTINCT FROM OLD.owner_user_id
      OR (OLD.kind = 'webhook' AND NEW.kind <> 'webhook')) THEN
    NEW.key_hash := NULL;
  END IF;

  IF NEW.mode = 'on' AND (TG_OP = 'INSERT' OR OLD.mode = 'off') THEN
	-- The scheduler persists FirstDue(armed_at) before it fires; past once targets remain eligible for a missed result.
    IF NEW.owner_user_id IS DISTINCT FROM NULLIF(current_setting('upmo.user_id', true), '')::uuid
      OR ('task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))) IS NOT TRUE
      OR ('automation:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))) IS NOT TRUE
      OR ('task:edit' = ANY (v_allow)) IS NOT TRUE
      OR ('automation:edit' = ANY (v_allow)) IS NOT TRUE THEN
      RAISE EXCEPTION 'tasks: automation owner' USING ERRCODE = '42501';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('tasks:automations:' || NEW.owner_user_id::text, 0::bigint));
    SELECT count(*)
    INTO v_on
    FROM (
      SELECT id, owner_user_id, mode
      FROM tasks.automations
      WHERE owner_user_id = NEW.owner_user_id
        AND mode = 'on'
        AND (TG_OP = 'INSERT' OR id <> NEW.id)
    ) AS on_automations;
    IF v_on >= 20 THEN
      RAISE EXCEPTION 'tasks: automation limit';
    END IF;
    NEW.failures := 0;
    IF TG_OP = 'UPDATE' AND OLD.reason = 'owner_left' THEN
      NEW.reason := OLD.reason;
    ELSE
      NEW.reason := '';
    END IF;
    NEW.armed_at := now();
    NEW.next_fire_at := NULL;
  ELSIF NEW.mode = 'off' THEN
    NEW.armed_at := NULL;
    NEW.next_fire_at := NULL;
  ELSIF TG_OP = 'UPDATE' AND (NEW.kind IS DISTINCT FROM OLD.kind OR NEW.spec IS DISTINCT FROM OLD.spec OR NEW.time_zone IS DISTINCT FROM OLD.time_zone) THEN
    NEW.armed_at := now();
    NEW.next_fire_at := NULL;
  END IF;

  -- Only a manager's reassign clears owner_left.
  IF TG_OP = 'UPDATE' AND NOT v_reassign AND OLD.reason = 'owner_left' AND NEW.reason IS DISTINCT FROM 'owner_left' THEN
    RAISE EXCEPTION 'tasks: automation owner left' USING ERRCODE = '42501';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER automations_arm
  BEFORE INSERT OR UPDATE ON tasks.automations
  FOR EACH ROW
  EXECUTE FUNCTION tasks.arm_automation();

-- +goose StatementBegin
CREATE FUNCTION tasks.count_automation_fire(p_id uuid, p_failed boolean)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_rows int;
BEGIN
  UPDATE tasks.automations
  SET failures = CASE WHEN p_failed THEN failures + 1 ELSE 0 END,
      mode = CASE WHEN p_failed AND failures + 1 >= 3 THEN 'off' ELSE mode END,
      reason = CASE WHEN p_failed AND failures + 1 >= 3 AND reason <> 'owner_left' THEN 'breaker' ELSE reason END
  WHERE id = p_id
    AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  GET DIAGNOSTICS v_rows = ROW_COUNT;
  IF v_rows = 0 THEN
    RAISE EXCEPTION 'tasks: automation gone';
  END IF;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.count_automation_fire(uuid, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.count_automation_fire(uuid, boolean) TO upmo_app, upmo_runner;

GRANT SELECT (id, owner_user_id, template_id, name, kind, spec, time_zone, armed_at, next_fire_at, notify, mode, failures, reason, scheduled_pending) ON tasks.automations TO upmo_app;
GRANT INSERT (owner_user_id, template_id, name, kind, spec, time_zone, notify) ON tasks.automations TO upmo_app;
GRANT UPDATE (name, kind, spec, time_zone, notify, mode, reason, owner_user_id) ON tasks.automations TO upmo_app;
GRANT DELETE ON tasks.automations TO upmo_app;
GRANT SELECT ON tasks.automation_fires TO upmo_app;
GRANT INSERT (automation_id, dedup_key, task_id, outcome, reason) ON tasks.automation_fires TO upmo_app;

-- Deleting an automation needs the delete names, not the edit names. Its
-- fires go with it; its tasks and its template stay.
CREATE POLICY automations_delete ON tasks.automations
  FOR DELETE TO upmo_app
  USING (
    owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'automation:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'task:delete' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND 'automation:delete' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
  );

-- tasks.cancel_pending_fires drops the scheduler's pending claims of one
-- automation when its owner reschedules or switches it off, so a late
-- finalize opens nothing. upmo_app holds no UPDATE on tasks.automation_fires;
-- the function writes them as the table owner, which the two policies below
-- admit only while upmo.automation_cancel is on inside the function.
-- +goose StatementBegin
CREATE FUNCTION tasks.cancel_pending_fires(p_id uuid, p_reason text)
RETURNS void
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_user uuid := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  v_allow text[] := string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',');
  v_owner uuid;
BEGIN
  IF p_reason IS NULL OR p_reason NOT IN ('rescheduled', 'disabled') THEN
    RAISE EXCEPTION 'tasks: cancel reason';
  END IF;
  IF ('task:view' = ANY (v_allow)) IS NOT TRUE
    OR ('automation:view' = ANY (v_allow)) IS NOT TRUE
    OR ('task:edit' = ANY (v_allow)) IS NOT TRUE
    OR ('automation:edit' = ANY (v_allow)) IS NOT TRUE THEN
    RAISE EXCEPTION 'tasks: automation owner' USING ERRCODE = '42501';
  END IF;
  PERFORM pg_catalog.set_config('upmo.automation_cancel', 'on', true);
  SELECT owner_user_id INTO v_owner FROM tasks.automations WHERE id = p_id FOR UPDATE;
  IF v_user IS NULL OR v_owner IS DISTINCT FROM v_user THEN
    PERFORM pg_catalog.set_config('upmo.automation_cancel', '', true);
    RAISE EXCEPTION 'tasks: automation owner' USING ERRCODE = '42501';
  END IF;
  UPDATE tasks.automation_fires
  SET outcome = 'skipped', reason = p_reason
  WHERE automation_id = p_id AND outcome = 'pending';
  UPDATE tasks.automations SET scheduled_pending = false WHERE id = p_id;
  PERFORM pg_catalog.set_config('upmo.automation_cancel', '', true);
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.cancel_pending_fires(uuid, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.cancel_pending_fires(uuid, text) TO upmo_app;

CREATE POLICY automations_owner_cancel ON tasks.automations
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND current_setting('upmo.automation_cancel', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND current_setting('upmo.automation_cancel', true) = 'on'
  );

CREATE POLICY automation_fires_owner_cancel ON tasks.automation_fires
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_fires'::regclass))
    AND current_setting('upmo.automation_cancel', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_fires'::regclass))
    AND current_setting('upmo.automation_cancel', true) = 'on'
  );

-- tasks.reassign_automation gives an automation to another active person. A
-- members:manage holder calls it. It switches the automation off, clears the
-- webhook key, the counters and owner_left, and for a new owner copies the
-- template with its steps and deliveries and drops the fire history, so the
-- new owner inherits no dedup key and sees no fire of the old owner. The same
-- owner keeps the template and the history; only the pending claims end.
-- Lock order: the person FOR SHARE (against identity.member_disable), then
-- the template, then the automation, the same template-first order as an
-- edit. It runs as the table owner, which the policies below admit only while
-- upmo.automation_reassign is on inside the function. It returns the
-- previous owner.
-- +goose StatementBegin
CREATE FUNCTION tasks.reassign_automation(p_id uuid, p_owner uuid)
RETURNS uuid
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_allow text[] := string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',');
  v_joined timestamptz;
  v_disabled timestamptz;
  v_tpl uuid;
  v_check uuid;
  v_old uuid;
  v_new_tpl uuid;
BEGIN
  IF ('members:manage' = ANY (v_allow)) IS NOT TRUE THEN
    RAISE EXCEPTION 'tasks: reassign' USING ERRCODE = '42501';
  END IF;
  SELECT joined_at, disabled_at INTO v_joined, v_disabled
  FROM identity.users
  WHERE id = p_owner
  FOR SHARE;
  IF NOT FOUND OR v_joined IS NULL OR v_disabled IS NOT NULL THEN
    RAISE EXCEPTION 'tasks: inactive owner';
  END IF;
  PERFORM pg_catalog.set_config('upmo.automation_reassign', 'on', true);
  SELECT template_id INTO v_tpl FROM tasks.automations WHERE id = p_id;
  IF NOT FOUND THEN
    PERFORM pg_catalog.set_config('upmo.automation_reassign', '', true);
    RAISE EXCEPTION 'tasks: automation gone';
  END IF;
  PERFORM 1 FROM tasks.templates WHERE id = v_tpl FOR UPDATE;
  SELECT template_id, owner_user_id INTO v_check, v_old FROM tasks.automations WHERE id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    PERFORM pg_catalog.set_config('upmo.automation_reassign', '', true);
    RAISE EXCEPTION 'tasks: automation gone';
  END IF;
  IF v_check IS DISTINCT FROM v_tpl THEN
    PERFORM pg_catalog.set_config('upmo.automation_reassign', '', true);
    RAISE EXCEPTION 'tasks: busy';
  END IF;
  IF p_owner <> v_old THEN
    INSERT INTO tasks.templates (owner_user_id, goal, agent_id, budget)
    SELECT p_owner, goal, agent_id, budget FROM tasks.templates WHERE id = v_tpl
    RETURNING id INTO v_new_tpl;
    INSERT INTO tasks.template_steps (template_id, seq, title)
    SELECT v_new_tpl, seq, title FROM tasks.template_steps WHERE template_id = v_tpl;
    INSERT INTO tasks.template_deliveries (template_id, seq, target)
    SELECT v_new_tpl, seq, target FROM tasks.template_deliveries WHERE template_id = v_tpl;
    DELETE FROM tasks.automation_fires WHERE automation_id = p_id;
  ELSE
    v_new_tpl := v_tpl;
    UPDATE tasks.automation_fires
    SET outcome = 'skipped', reason = 'disabled'
    WHERE automation_id = p_id AND outcome = 'pending';
  END IF;
  UPDATE tasks.automations
  SET owner_user_id = p_owner,
      template_id = v_new_tpl,
      mode = 'off',
      armed_at = NULL,
      next_fire_at = NULL,
      key_hash = NULL,
      scheduled_pending = false,
      failures = 0,
      reason = CASE WHEN reason = 'owner_left' THEN '' ELSE reason END
  WHERE id = p_id;
  PERFORM pg_catalog.set_config('upmo.automation_reassign', '', true);
  RETURN v_old;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.reassign_automation(uuid, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.reassign_automation(uuid, uuid) TO upmo_app;

CREATE POLICY automations_owner_reassign ON tasks.automations
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  );

CREATE POLICY templates_owner_reassign ON tasks.templates
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.templates'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.templates'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  );

CREATE POLICY template_steps_owner_reassign ON tasks.template_steps
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.template_steps'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.template_steps'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  );

CREATE POLICY template_deliveries_owner_reassign ON tasks.template_deliveries
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.template_deliveries'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.template_deliveries'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  );

CREATE POLICY automation_fires_owner_reassign ON tasks.automation_fires
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_fires'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_fires'::regclass))
    AND current_setting('upmo.automation_reassign', true) = 'on'
  );

CREATE POLICY automation_fires_owner_sweep_select ON tasks.automation_fires
  FOR SELECT
  USING (
    fired_at < now() - interval '90 days'
    AND current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_fires'::regclass))
  );

CREATE POLICY automation_fires_owner_sweep_delete ON tasks.automation_fires
  FOR DELETE
  USING (
    fired_at < now() - interval '90 days'
    AND current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automation_fires'::regclass))
  );

-- tasks.open_child_count counts the open children of every task, for the
-- ceiling, so it must see rows the caller may not. It runs as the owner of the
-- table, and this policy admits that role to the open children and nothing
-- else, like chat.deltas_sweep_select. It holds for an owner that is neither a
-- superuser nor BYPASSRLS, since FORCE applies to an owner too. Without it
-- such an owner would count only what the caller may see.
CREATE POLICY tasks_owner_open_children ON tasks.tasks
  FOR SELECT
  USING (
    parent_id IS NOT NULL
    AND status NOT IN ('Done', 'Failed')
    AND current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.tasks'::regclass))
  );

CREATE POLICY tasks_owner_escrow_select ON tasks.tasks
  FOR SELECT
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.tasks'::regclass))
    AND (
      id IN (
        SELECT probe.item::uuid
        FROM unnest(string_to_array(current_setting('upmo.escrow_probe', true), ',')) AS probe(item)
        WHERE probe.item ~ '^[0-9a-fA-F-]{36}$'
      )
      OR parent_id = NULLIF(current_setting('upmo.escrow_child_of', true), '')::uuid
    )
  );

CREATE POLICY tasks_owner_escrow_update ON tasks.tasks
  FOR UPDATE
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.tasks'::regclass))
    AND id IN (
      SELECT probe.item::uuid
      FROM unnest(string_to_array(current_setting('upmo.escrow_probe', true), ',')) AS probe(item)
      WHERE probe.item ~ '^[0-9a-fA-F-]{36}$'
    )
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.tasks'::regclass))
    AND id IN (
      SELECT probe.item::uuid
      FROM unnest(string_to_array(current_setting('upmo.escrow_probe', true), ',')) AS probe(item)
      WHERE probe.item ~ '^[0-9a-fA-F-]{36}$'
    )
  );

CREATE POLICY chat_events_owner_budget_select ON tasks.chat_events
  FOR SELECT
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.chat_events'::regclass))
    AND task_id IN (
      SELECT probe.item::uuid
      FROM unnest(string_to_array(current_setting('upmo.escrow_probe', true), ',')) AS probe(item)
      WHERE probe.item ~ '^[0-9a-fA-F-]{36}$'
    )
  );

CREATE POLICY chat_events_owner_budget_insert ON tasks.chat_events
  FOR INSERT
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.chat_events'::regclass))
    AND body = 'Budget exhausted.'
    AND task_id IN (
      SELECT probe.item::uuid
      FROM unnest(string_to_array(current_setting('upmo.escrow_probe', true), ',')) AS probe(item)
      WHERE probe.item ~ '^[0-9a-fA-F-]{36}$'
    )
  );

-- tasks.automation_exists checks whether an automation id exists when setting
-- a spend limit, returning only a boolean so callers without task:view or
-- members:manage never read automation columns. Because tasks.automations has
-- FORCE ROW LEVEL SECURITY, an owner that is neither a superuser nor BYPASSRLS
-- needs this policy for the SECURITY DEFINER function to see rows across
-- owners. Setting upmo.automation_probe transaction-locally around the EXISTS
-- check and clearing it before returning limits the owner policy to that single
-- probed id. tasks.automations_due below is the one other function that reads
-- automations across owners as the table owner, through its own setting and
-- policy. upmo_app holds EXECUTE only on this function.
-- +goose StatementBegin
CREATE FUNCTION tasks.automation_exists(p_id uuid)
RETURNS boolean
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_exists boolean;
BEGIN
  IF p_id IS NULL THEN
    RETURN false;
  END IF;

  PERFORM pg_catalog.set_config('upmo.automation_probe', p_id::text, true);

  SELECT EXISTS (
    SELECT 1
    FROM tasks.automations
    WHERE id = p_id
  )
  INTO v_exists;

  PERFORM pg_catalog.set_config('upmo.automation_probe', '', true);

  RETURN v_exists;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.automation_exists(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.automation_exists(uuid) TO upmo_app;

CREATE POLICY automations_owner_exists ON tasks.automations
  FOR SELECT
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND id = NULLIF(current_setting('upmo.automation_probe', true), '')::uuid
  );

-- +goose StatementBegin
CREATE FUNCTION tasks.automations_due(p_limit int)
RETURNS TABLE (id uuid, owner_user_id uuid, kind text, spec text, time_zone text, armed_at timestamptz, next_fire_at timestamptz)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
  PERFORM pg_catalog.set_config('upmo.automations_due', 'on', true);
  RETURN QUERY
  SELECT automation.id, automation.owner_user_id, automation.kind, automation.spec, automation.time_zone, automation.armed_at, automation.next_fire_at
  FROM tasks.automations AS automation
  WHERE automation.kind IN ('cron', 'once')
    AND ((automation.mode = 'on' AND (automation.next_fire_at IS NULL OR automation.next_fire_at <= now())) OR automation.scheduled_pending)
  ORDER BY automation.scheduled_pending DESC, automation.next_fire_at NULLS FIRST, automation.id
  LIMIT GREATEST(p_limit, 0);
  PERFORM pg_catalog.set_config('upmo.automations_due', '', true);
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.automations_due(int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.automations_due(int) TO upmo_runner;

CREATE POLICY automations_owner_due ON tasks.automations
  FOR SELECT
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.automations'::regclass))
    AND current_setting('upmo.automations_due', true) = 'on'
    AND kind IN ('cron', 'once')
    AND ((mode = 'on' AND (next_fire_at IS NULL OR next_fire_at <= now())) OR scheduled_pending)
  );

-- A task event or a chat line announces itself to the stream hub of every
-- brain process. The payload carries ids only: the hub reads the rows. NOTIFY
-- is queued in the writing transaction and sent when it commits, so a
-- rollback sends nothing. It is not durable: the hub replays from the tables
-- after a reconnect and on a timer.

-- +goose StatementBegin
CREATE FUNCTION tasks.stream_notify()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  PERFORM pg_notify('task_stream', json_build_object('task', NEW.task_id, 'id', NEW.id)::text);
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER task_events_stream_notify
  AFTER INSERT ON tasks.task_events
  FOR EACH ROW
  EXECUTE FUNCTION tasks.stream_notify();

CREATE TRIGGER chat_events_stream_notify
  AFTER INSERT ON tasks.chat_events
  FOR EACH ROW
  EXECUTE FUNCTION tasks.stream_notify();

CREATE TABLE tasks.approvals (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  task_id uuid NOT NULL REFERENCES tasks.tasks (id),
  user_id uuid NOT NULL,
  tool text NOT NULL,
  reason text NOT NULL,
  action text NOT NULL,
  preview text NOT NULL DEFAULT '',
  answer text NOT NULL DEFAULT '',
  from_status text NOT NULL DEFAULT 'Working',
  calls jsonb[] NOT NULL DEFAULT '{}'::jsonb[],
  untrusted_origin boolean NOT NULL DEFAULT false,
  state text NOT NULL DEFAULT 'pending',
  created_at timestamptz NOT NULL DEFAULT now(),
  decided_at timestamptz,
  CONSTRAINT approvals_tool_check CHECK (char_length(tool) BETWEEN 1 AND 64),
  CONSTRAINT approvals_reason_check CHECK (
    reason IN ('ask', 'expired', 'plan', 'question', 'trifecta', 'writeguard', 'stalled', 'failing', 'review_limit', 'unknown')
  ),
  CONSTRAINT approvals_action_check CHECK (char_length(action) BETWEEN 1 AND 200),
  CONSTRAINT approvals_preview_check CHECK (char_length(preview) <= 4000),
  CONSTRAINT approvals_answer_check CHECK (char_length(answer) <= 4000),
  CONSTRAINT approvals_from_status_check CHECK (from_status IN ('Planning', 'Working', 'Verifying')),
  CONSTRAINT approvals_state_check CHECK (state IN ('pending', 'approved', 'denied', 'closed')),
  CONSTRAINT approvals_decided_check CHECK ((state = 'pending') = (decided_at IS NULL))
);

CREATE UNIQUE INDEX approvals_one_pending
  ON tasks.approvals (task_id)
  WHERE state = 'pending';

CREATE INDEX approvals_user_idx ON tasks.approvals (user_id, created_at DESC);

ALTER TABLE tasks.approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.approvals FORCE ROW LEVEL SECURITY;

-- An approval can hold private data, so only the task owner and an editor,
-- whose guards read the row, see it. Another viewer gets tasks.waiting_reason.
CREATE POLICY approvals_select ON tasks.approvals
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (
        task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
        OR identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      )
  ));

CREATE POLICY approvals_insert ON tasks.approvals
  FOR INSERT
  WITH CHECK (
    user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND 'task:edit' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.owner_user_id = user_id
    )
  );

CREATE POLICY approvals_update ON tasks.approvals
  FOR UPDATE
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY approvals_close ON tasks.approvals
  FOR UPDATE
  USING (
    state = 'pending'
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.status IN ('Done', 'Failed')
    )
  )
  WITH CHECK (state = 'closed');

CREATE POLICY approvals_close_read ON tasks.approvals
  FOR SELECT
  USING (
    state IN ('pending', 'closed')
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.status IN ('Done', 'Failed')
        AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
    )
  );

-- +goose StatementBegin
CREATE FUNCTION tasks.decide_once()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF OLD.state <> 'pending' THEN
    RAISE EXCEPTION 'tasks: approval';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER approvals_decide_once
  BEFORE UPDATE ON tasks.approvals
  FOR EACH ROW
  EXECUTE FUNCTION tasks.decide_once();

-- +goose StatementBegin
CREATE FUNCTION tasks.approvals_owner_decides()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  task_owner uuid;
  is_runner boolean;
  caller_id uuid;
BEGIN
  SELECT task.owner_user_id, task.runner_owned
    INTO task_owner, is_runner
  FROM tasks.tasks AS task
  WHERE task.id = NEW.task_id;
  IF NOT COALESCE(is_runner, false) THEN
    RETURN NEW;
  END IF;
  caller_id := NULLIF(pg_catalog.current_setting('upmo.user_id', true), '')::uuid;
  IF caller_id IS DISTINCT FROM task_owner
     AND NOT (OLD.state = 'pending' AND NEW.state = 'closed') THEN
    RAISE EXCEPTION 'tasks: owner decides';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER approvals_owner_decides
  BEFORE UPDATE ON tasks.approvals
  FOR EACH ROW
  EXECUTE FUNCTION tasks.approvals_owner_decides();

GRANT SELECT, INSERT ON tasks.approvals TO upmo_app;
GRANT UPDATE (state, decided_at, answer) ON tasks.approvals TO upmo_app;

-- tasks.waiting_reason gives anyone who may view a task the one word of why it
-- waits, and nothing else of the approval. It checks identity.may itself,
-- because the table owner also sees open children through
-- tasks_owner_open_children. Because tasks.approvals has FORCE ROW LEVEL
-- SECURITY, an owner that is neither a superuser nor BYPASSRLS reads the
-- pending row through approvals_owner_reason, which admits only the task set
-- transaction-locally in upmo.approval_probe; the function clears it before
-- returning. upmo_app holds EXECUTE only on the function.
-- +goose StatementBegin
CREATE FUNCTION tasks.waiting_reason(p_task uuid)
RETURNS text
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_reason text;
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = p_task
      AND task.status = 'Needs approval'
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ) THEN
    RETURN NULL;
  END IF;

  PERFORM pg_catalog.set_config('upmo.approval_probe', p_task::text, true);

  SELECT approval.reason INTO v_reason
  FROM tasks.approvals AS approval
  WHERE approval.task_id = p_task AND approval.state = 'pending';

  PERFORM pg_catalog.set_config('upmo.approval_probe', '', true);

  RETURN v_reason;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION tasks.waiting_reason(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tasks.waiting_reason(uuid) TO upmo_app;

CREATE POLICY approvals_owner_reason ON tasks.approvals
  FOR SELECT
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.approvals'::regclass))
    AND state = 'pending'
    AND task_id = NULLIF(current_setting('upmo.approval_probe', true), '')::uuid
  );

-- A change a person's task list or approvals list shows wakes that person's
-- account streams. The payload holds the person's id alone: the hub reads the
-- lists again with that person's own access. NOTIFY is sent on commit, so a
-- rollback wakes nobody. A lease renewal moves no listed field and wakes
-- nobody; a change of tasks.runs alone is left to the hub's timer.

-- +goose StatementBegin
CREATE FUNCTION tasks.account_notify_task()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  PERFORM pg_notify('account_stream', json_build_object('person', NEW.owner_user_id)::text);
  IF TG_OP = 'UPDATE' AND OLD.owner_user_id IS DISTINCT FROM NEW.owner_user_id THEN
    PERFORM pg_notify('account_stream', json_build_object('person', OLD.owner_user_id)::text);
  END IF;
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tasks_account_notify_insert
  AFTER INSERT ON tasks.tasks
  FOR EACH ROW
  EXECUTE FUNCTION tasks.account_notify_task();

CREATE TRIGGER tasks_account_notify_update
  AFTER UPDATE ON tasks.tasks
  FOR EACH ROW
  WHEN (
    OLD.goal IS DISTINCT FROM NEW.goal
    OR OLD.status IS DISTINCT FROM NEW.status
    OR OLD.budget IS DISTINCT FROM NEW.budget
    OR OLD.spent IS DISTINCT FROM NEW.spent
    OR OLD.pause_reason IS DISTINCT FROM NEW.pause_reason
    OR OLD.awaiting IS DISTINCT FROM NEW.awaiting
    OR OLD.agent_id IS DISTINCT FROM NEW.agent_id
    OR OLD.visibility IS DISTINCT FROM NEW.visibility
    OR OLD.visibility_team_id IS DISTINCT FROM NEW.visibility_team_id
    OR OLD.owner_user_id IS DISTINCT FROM NEW.owner_user_id
  )
  EXECUTE FUNCTION tasks.account_notify_task();

-- +goose StatementBegin
CREATE FUNCTION tasks.account_notify_approval()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  PERFORM pg_notify('account_stream', json_build_object('person', NEW.user_id)::text);
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER approvals_account_notify
  AFTER INSERT OR UPDATE OF state ON tasks.approvals
  FOR EACH ROW
  EXECUTE FUNCTION tasks.account_notify_approval();

CREATE TABLE tasks.findings (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  task_id uuid NOT NULL REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  run_id uuid REFERENCES tasks.runs (id) ON DELETE CASCADE,
  kind text NOT NULL DEFAULT 'finding',
  title text NOT NULL DEFAULT '',
  body text NOT NULL,
  source_ref text NOT NULL DEFAULT '',
  untrusted boolean NOT NULL DEFAULT false,
  private_read boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT findings_kind_check CHECK (kind IN ('finding', 'output', 'tool_output')),
  CONSTRAINT findings_body_check CHECK (octet_length(body) <= 262144)
);

CREATE INDEX findings_task_idx ON tasks.findings (task_id, created_at);

ALTER TABLE tasks.findings ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.findings FORCE ROW LEVEL SECURITY;

CREATE POLICY findings_owner ON tasks.findings
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.findings'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.findings'::regclass))
  );

CREATE POLICY findings_select ON tasks.findings
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT tasks.findings.private_read OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ));

GRANT SELECT ON tasks.findings TO upmo_app;

CREATE TABLE tasks.turns (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  task_id uuid NOT NULL REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  run_id uuid NOT NULL REFERENCES tasks.runs (id) ON DELETE CASCADE,
  seq int NOT NULL,
  role text NOT NULL,
  actor text NOT NULL,
  body text NOT NULL DEFAULT '',
  tool_calls jsonb,
  tool_name text NOT NULL DEFAULT '',
  tool_id text NOT NULL DEFAULT '',
  is_error boolean NOT NULL DEFAULT false,
  offloaded boolean NOT NULL DEFAULT false,
  tainted boolean NOT NULL DEFAULT false,
  private_read boolean NOT NULL DEFAULT false,
  model text NOT NULL DEFAULT '',
  input_tokens int NOT NULL DEFAULT 0,
  output_tokens int NOT NULL DEFAULT 0,
  cost_micro_usd bigint,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (run_id, seq),
  CONSTRAINT turns_seq_check CHECK (seq > 0),
  CONSTRAINT turns_role_check CHECK (role IN ('user', 'assistant', 'tool', 'blocked', 'simulated')),
  CONSTRAINT turns_actor_check CHECK (actor IN ('person', 'planner', 'worker', 'verifier', 'core')),
  CONSTRAINT turns_body_check CHECK (octet_length(body) <= 262144)
);

CREATE INDEX turns_task_idx ON tasks.turns (task_id, seq);

ALTER TABLE tasks.turns ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.turns FORCE ROW LEVEL SECURITY;

CREATE POLICY turns_owner ON tasks.turns
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.turns'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.turns'::regclass))
  );

CREATE POLICY turns_select ON tasks.turns
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT tasks.turns.private_read OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ));

GRANT SELECT ON tasks.turns TO upmo_app;

-- A live row holds the whole text so far of the runner turn in flight, one
-- row per task. Only the claim holder writes it (Store.WriteLiveText); every
-- end of the claim blanks it (tasks.blank_live_turn), and the saved turn in
-- tasks.turns takes its place. A private one is the owner's only, as in
-- turns_select.
CREATE TABLE tasks.live_turns (
  task_id uuid PRIMARY KEY REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  id uuid NOT NULL DEFAULT uuidv7(),
  body text NOT NULL DEFAULT '',
  private_read boolean NOT NULL DEFAULT false,
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT live_turns_body_check CHECK (octet_length(body) <= 262144)
);

ALTER TABLE tasks.live_turns ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.live_turns FORCE ROW LEVEL SECURITY;

CREATE POLICY live_turns_owner ON tasks.live_turns
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.live_turns'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.live_turns'::regclass))
  );

CREATE POLICY live_turns_select ON tasks.live_turns
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
      AND (NOT tasks.live_turns.private_read OR task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  ));

GRANT SELECT ON tasks.live_turns TO upmo_app;

CREATE TRIGGER live_turns_stream_notify
  AFTER INSERT OR UPDATE ON tasks.live_turns
  FOR EACH ROW
  EXECUTE FUNCTION tasks.stream_notify();

-- Every end of a claim sets claim_token to NULL or to another token, so a
-- change of it blanks the live text with a new id: no live text outlives its
-- claim. It is an AFTER trigger on any update, not UPDATE OF claim_token,
-- which would miss the change tasks_clear_terminal_claim makes.
-- +goose StatementBegin
CREATE FUNCTION tasks.blank_live_turn()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
  UPDATE tasks.live_turns
  SET id = uuidv7(), body = '', updated_at = now()
  WHERE task_id = NEW.id AND body <> '';
  RETURN NULL;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION tasks.blank_live_turn() FROM PUBLIC;

CREATE TRIGGER tasks_blank_live_turn
  AFTER UPDATE ON tasks.tasks
  FOR EACH ROW
  WHEN (OLD.claim_token IS DISTINCT FROM NEW.claim_token)
  EXECUTE FUNCTION tasks.blank_live_turn();

CREATE TABLE tasks.action_logs (
  scope_id uuid NOT NULL,
  call_id text NOT NULL,
  task_id uuid NOT NULL REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  run_id uuid REFERENCES tasks.runs (id) ON DELETE CASCADE,
  user_id uuid NOT NULL,
  tool_name text NOT NULL,
  action text NOT NULL DEFAULT '',
  preview text NOT NULL DEFAULT '',
  state text NOT NULL,
  untrusted_origin boolean NOT NULL DEFAULT false,
  dry_run boolean NOT NULL DEFAULT false,
  response_digest text NOT NULL DEFAULT '',
  error_text text NOT NULL DEFAULT '',
  executed_at timestamptz NOT NULL DEFAULT now(),
  completed_at timestamptz,
  PRIMARY KEY (scope_id, call_id),
  CONSTRAINT action_logs_call_id_check CHECK (char_length(call_id) BETWEEN 1 AND 200),
  CONSTRAINT action_logs_state_check CHECK (state IN ('dialing', 'done', 'failed', 'simulated'))
);

CREATE INDEX action_logs_task_idx ON tasks.action_logs (task_id, executed_at DESC);

ALTER TABLE tasks.action_logs ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.action_logs FORCE ROW LEVEL SECURITY;

CREATE POLICY action_logs_owner ON tasks.action_logs
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.action_logs'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.action_logs'::regclass))
  );

CREATE POLICY action_logs_select ON tasks.action_logs
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('view', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY action_logs_insert ON tasks.action_logs
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

CREATE POLICY action_logs_update ON tasks.action_logs
  FOR UPDATE
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
  ));

GRANT SELECT, INSERT ON tasks.action_logs TO upmo_app;
GRANT UPDATE (state, response_digest, error_text, completed_at) ON tasks.action_logs TO upmo_app;

CREATE TABLE tasks.settlements (
  task_id uuid NOT NULL REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  claim_token uuid NOT NULL,
  amount bigint NOT NULL CHECK (amount >= 0),
  at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, claim_token)
);

ALTER TABLE tasks.settlements ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.settlements FORCE ROW LEVEL SECURITY;

CREATE POLICY settlements_owner ON tasks.settlements
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.settlements'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.settlements'::regclass))
  );

CREATE TABLE tasks.orphan_charges (
  task_id uuid NOT NULL REFERENCES tasks.tasks (id) ON DELETE CASCADE,
  token uuid NOT NULL,
  amount bigint NOT NULL CHECK (amount > 0),
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (task_id, token)
);

ALTER TABLE tasks.orphan_charges ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.orphan_charges FORCE ROW LEVEL SECURITY;

CREATE POLICY orphan_charges_owner ON tasks.orphan_charges
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.orphan_charges'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.orphan_charges'::regclass))
  );

REVOKE ALL ON tasks.orphan_charges FROM PUBLIC;
REVOKE ALL ON tasks.orphan_charges FROM upmo_app;

CREATE TABLE tasks.run_history (
  run_id uuid PRIMARY KEY REFERENCES tasks.runs (id) ON DELETE CASCADE,
  history jsonb NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT run_history_array_check CHECK (jsonb_typeof(history) = 'array'),
  CONSTRAINT run_history_size_check CHECK (octet_length(history::text) <= 2097152)
);

ALTER TABLE tasks.run_history ENABLE ROW LEVEL SECURITY;
ALTER TABLE tasks.run_history FORCE ROW LEVEL SECURITY;

CREATE POLICY run_history_owner ON tasks.run_history
  FOR ALL
  USING (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.run_history'::regclass))
  )
  WITH CHECK (
    current_user = pg_catalog.pg_get_userbyid(
      (SELECT relowner FROM pg_catalog.pg_class WHERE oid = 'tasks.run_history'::regclass))
  );

-- upmo_runner writes the runner columns upmo_app may not: the check batches
-- and passes (Record), the plan and brake counters, the spend and the taint,
-- and the agent loop's turn commit. Brain sets the task owner's settings on
-- each of those transactions, and every runner policy admits only rows of
-- the task whose owner is upmo.user_id, the same test the statements make.
GRANT USAGE ON SCHEMA tasks TO upmo_runner;
GRANT EXECUTE ON FUNCTION identity.may(text, text, uuid, text, uuid, uuid) TO upmo_runner;
GRANT SELECT ON tasks.tasks TO upmo_runner;
GRANT UPDATE (
  status, cause, passes, plan, plan_digest, result, stalls, failures, replanned, last_gap,
  spent, reserved, paused, tainted, private_read, claim_token, lease_until, awaiting, updated_at,
  parent_seen, decision_seen
) ON tasks.tasks TO upmo_runner;
GRANT SELECT, INSERT ON tasks.checks TO upmo_runner;
GRANT SELECT ON tasks.review_findings TO upmo_runner;
GRANT INSERT (task_id, seq, unit, criterion, title, detail, evidence, blocking, round) ON tasks.review_findings TO upmo_runner;
GRANT UPDATE (state, round) ON tasks.review_findings TO upmo_runner;
GRANT SELECT, INSERT ON tasks.findings TO upmo_runner;
GRANT SELECT, INSERT ON tasks.turns TO upmo_runner;
GRANT SELECT, INSERT, UPDATE ON tasks.live_turns TO upmo_runner;
GRANT SELECT, INSERT ON tasks.approvals TO upmo_runner;
GRANT UPDATE (state, decided_at) ON tasks.approvals TO upmo_runner;
GRANT SELECT, INSERT ON tasks.task_events TO upmo_runner;
GRANT SELECT, INSERT ON tasks.chat_events TO upmo_runner;
GRANT SELECT ON tasks.runs TO upmo_runner;
-- runs_born runs at commit as the session role; it reads the admit event of
-- a run that spawn_child or wake_parents queued.
GRANT SELECT ON tasks.run_events TO upmo_runner;
GRANT UPDATE (turn_seq, msg_seq, snoozes) ON tasks.runs TO upmo_runner;
GRANT SELECT, INSERT, UPDATE (amount) ON tasks.settlements TO upmo_runner;
GRANT SELECT, INSERT ON tasks.orphan_charges TO upmo_runner;
GRANT SELECT, INSERT, UPDATE (history, updated_at) ON tasks.run_history TO upmo_runner;
GRANT SELECT (id, owner_user_id, kind, spec, time_zone, mode, armed_at, next_fire_at, reason, scheduled_pending) ON tasks.automations TO upmo_runner;
GRANT UPDATE (next_fire_at, mode, scheduled_pending) ON tasks.automations TO upmo_runner;
GRANT SELECT, INSERT (automation_id, dedup_key, task_id, outcome, reason), UPDATE (task_id, outcome, reason) ON tasks.automation_fires TO upmo_runner;
GRANT INSERT (owner_user_id, visibility, goal, status, allow, automation_id, budget, runner_owned, agent_id, plan_approval, tainted) ON tasks.tasks TO upmo_runner;
GRANT INSERT ON tasks.runs TO upmo_runner;
GRANT INSERT ON tasks.run_events TO upmo_runner;

CREATE POLICY tasks_runner_select ON tasks.tasks
  FOR SELECT TO upmo_runner
  USING (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY tasks_runner_update ON tasks.tasks
  FOR UPDATE TO upmo_runner
  USING (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

-- A run carries its owner's live permissions, members:manage included, and the
-- app policies on this table admit every role. The runner still reaches only
-- the owner's rows.
CREATE POLICY automations_runner_own ON tasks.automations
  AS RESTRICTIVE FOR ALL TO upmo_runner
  USING (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY automations_runner_select ON tasks.automations
  FOR SELECT TO upmo_runner
  USING (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY automations_runner_update ON tasks.automations
  FOR UPDATE TO upmo_runner
  USING (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY automation_fires_runner_select ON tasks.automation_fires
  FOR SELECT TO upmo_runner USING (EXISTS (SELECT 1 FROM tasks.automations AS a WHERE a.id = automation_id AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));
CREATE POLICY automation_fires_runner_insert ON tasks.automation_fires
  FOR INSERT TO upmo_runner WITH CHECK (EXISTS (SELECT 1 FROM tasks.automations AS a WHERE a.id = automation_id AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));
CREATE POLICY automation_fires_runner_update ON tasks.automation_fires
  FOR UPDATE TO upmo_runner USING (EXISTS (SELECT 1 FROM tasks.automations AS a WHERE a.id = automation_id AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)) WITH CHECK (EXISTS (SELECT 1 FROM tasks.automations AS a WHERE a.id = automation_id AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));

CREATE POLICY automation_fires_runner_own ON tasks.automation_fires
  AS RESTRICTIVE FOR ALL TO upmo_runner
  USING (EXISTS (SELECT 1 FROM tasks.automations AS a WHERE a.id = automation_id AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid))
  WITH CHECK (EXISTS (SELECT 1 FROM tasks.automations AS a WHERE a.id = automation_id AND a.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));

CREATE POLICY checks_runner_select ON tasks.checks
  FOR SELECT TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY checks_runner_insert ON tasks.checks
  FOR INSERT TO upmo_runner
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY review_findings_runner_select ON tasks.review_findings
  FOR SELECT TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.runner_owned
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY review_findings_runner_insert ON tasks.review_findings
  FOR INSERT TO upmo_runner
  WITH CHECK (
    state = 'open'
    AND settled_by IS NULL
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.runner_owned
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
        AND task.status = 'Verifying'
    )
  );

CREATE POLICY review_findings_runner_update ON tasks.review_findings
  FOR UPDATE TO upmo_runner
  USING (
    state = 'open'
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.runner_owned
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
        AND task.status IN ('Planning', 'Verifying')
    )
  )
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.runner_owned
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
      AND ((state = 'dismissed' AND task.status = 'Planning')
        OR (state IN ('open', 'fixed') AND task.status = 'Verifying'))
  ));

CREATE POLICY findings_runner ON tasks.findings
  FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (
    kind IN ('output', 'tool_output')
    AND EXISTS (
      SELECT 1 FROM tasks.tasks AS task
      WHERE task.id = task_id
        AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    )
  );

CREATE POLICY turns_runner ON tasks.turns
  FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY live_turns_runner ON tasks.live_turns
  FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY task_events_runner ON tasks.task_events
  FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY chat_events_runner ON tasks.chat_events
  FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY chat_events_runner_owner_only ON tasks.chat_events
  AS RESTRICTIVE FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY approvals_runner ON tasks.approvals
  FOR ALL TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
      AND user_id = task.owner_user_id
  ));

CREATE POLICY runs_runner_select ON tasks.runs
  FOR SELECT TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY runs_runner_update ON tasks.runs
  FOR UPDATE TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY runs_runner_owner_only ON tasks.runs
  AS RESTRICTIVE FOR ALL TO upmo_runner USING (EXISTS (SELECT 1 FROM tasks.tasks AS task WHERE task.id = task_id AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)) WITH CHECK (EXISTS (SELECT 1 FROM tasks.tasks AS task WHERE task.id = task_id AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));
CREATE POLICY run_events_runner_owner_only ON tasks.run_events
  AS RESTRICTIVE FOR ALL TO upmo_runner USING (EXISTS (SELECT 1 FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id WHERE run.id = run_id AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)) WITH CHECK (EXISTS (SELECT 1 FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id WHERE run.id = run_id AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));
CREATE POLICY run_events_runner ON tasks.run_events
  FOR INSERT TO upmo_runner WITH CHECK (EXISTS (SELECT 1 FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id WHERE run.id = run_id AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid));

CREATE POLICY settlements_runner_select ON tasks.settlements
  FOR SELECT TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY settlements_runner_insert ON tasks.settlements
  FOR INSERT TO upmo_runner
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY settlements_runner_update ON tasks.settlements
  FOR UPDATE TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY orphan_charges_runner_select ON tasks.orphan_charges
  FOR SELECT TO upmo_runner
  USING (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY orphan_charges_runner_insert ON tasks.orphan_charges
  FOR INSERT TO upmo_runner
  WITH CHECK (EXISTS (
    SELECT 1 FROM tasks.tasks AS task
    WHERE task.id = task_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY run_history_runner_select ON tasks.run_history
  FOR SELECT TO upmo_runner
  USING (EXISTS (
    SELECT 1
    FROM tasks.runs AS run
    JOIN tasks.tasks AS task ON task.id = run.task_id
    WHERE run.id = run_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY run_history_runner_insert ON tasks.run_history
  FOR INSERT TO upmo_runner
  WITH CHECK (EXISTS (
    SELECT 1
    FROM tasks.runs AS run
    JOIN tasks.tasks AS task ON task.id = run.task_id
    WHERE run.id = run_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

CREATE POLICY run_history_runner_update ON tasks.run_history
  FOR UPDATE TO upmo_runner
  USING (EXISTS (
    SELECT 1
    FROM tasks.runs AS run
    JOIN tasks.tasks AS task ON task.id = run.task_id
    WHERE run.id = run_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ))
  WITH CHECK (EXISTS (
    SELECT 1
    FROM tasks.runs AS run
    JOIN tasks.tasks AS task ON task.id = run.task_id
    WHERE run.id = run_id
      AND task.owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
  ));

-- +goose Down

DROP POLICY IF EXISTS chat_events_runner_owner_only ON tasks.chat_events;
DROP POLICY IF EXISTS chat_events_runner ON tasks.chat_events;
REVOKE SELECT, INSERT ON tasks.chat_events FROM upmo_runner;

DROP TRIGGER IF EXISTS tasks_blank_live_turn ON tasks.tasks;
DROP FUNCTION IF EXISTS tasks.blank_live_turn();
DROP TRIGGER IF EXISTS live_turns_stream_notify ON tasks.live_turns;
DROP TABLE IF EXISTS tasks.live_turns;

DROP TABLE IF EXISTS tasks.run_history;
DROP TABLE IF EXISTS tasks.orphan_charges;
DROP TABLE IF EXISTS tasks.settlements;
DROP TABLE IF EXISTS tasks.action_logs;
DROP TABLE IF EXISTS tasks.turns;
DROP TABLE IF EXISTS tasks.findings;
DROP TRIGGER IF EXISTS approvals_account_notify ON tasks.approvals;
DROP FUNCTION IF EXISTS tasks.account_notify_approval();
DROP TRIGGER IF EXISTS tasks_account_notify_update ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_account_notify_insert ON tasks.tasks;
DROP FUNCTION IF EXISTS tasks.account_notify_task();
DROP POLICY IF EXISTS approvals_owner_reason ON tasks.approvals;
DROP FUNCTION IF EXISTS tasks.waiting_reason(uuid);
DROP TRIGGER IF EXISTS approvals_owner_decides ON tasks.approvals;
DROP FUNCTION IF EXISTS tasks.approvals_owner_decides();
DROP TRIGGER IF EXISTS approvals_decide_once ON tasks.approvals;
DROP FUNCTION IF EXISTS tasks.decide_once();
DROP TABLE IF EXISTS tasks.approvals;
DROP TRIGGER IF EXISTS chat_events_stream_notify ON tasks.chat_events;
DROP TRIGGER IF EXISTS task_events_stream_notify ON tasks.task_events;
DROP FUNCTION IF EXISTS tasks.stream_notify();
DROP POLICY IF EXISTS automation_fires_owner_sweep_delete ON tasks.automation_fires;
DROP POLICY IF EXISTS automation_fires_owner_sweep_select ON tasks.automation_fires;
DROP POLICY IF EXISTS automation_fires_runner_update ON tasks.automation_fires;
DROP POLICY IF EXISTS automation_fires_runner_insert ON tasks.automation_fires;
DROP POLICY IF EXISTS automation_fires_runner_select ON tasks.automation_fires;
DROP POLICY IF EXISTS automation_fires_runner_own ON tasks.automation_fires;
DROP POLICY IF EXISTS run_events_runner ON tasks.run_events;
DROP POLICY IF EXISTS run_events_runner_owner_only ON tasks.run_events;
DROP POLICY IF EXISTS runs_runner_owner_only ON tasks.runs;
DROP POLICY IF EXISTS automations_runner_update ON tasks.automations;
DROP POLICY IF EXISTS automations_runner_select ON tasks.automations;
DROP POLICY IF EXISTS automations_runner_own ON tasks.automations;
DROP POLICY IF EXISTS automations_owner_due ON tasks.automations;
DROP FUNCTION IF EXISTS tasks.automations_due(int);
DROP POLICY IF EXISTS automations_owner_exists ON tasks.automations;
DROP FUNCTION IF EXISTS tasks.automation_exists(uuid);
DROP POLICY IF EXISTS tasks_owner_open_children ON tasks.tasks;
DROP POLICY IF EXISTS tasks_owner_escrow_select ON tasks.tasks;
DROP POLICY IF EXISTS tasks_owner_escrow_update ON tasks.tasks;
DROP POLICY IF EXISTS chat_events_owner_budget_select ON tasks.chat_events;
DROP POLICY IF EXISTS chat_events_owner_budget_insert ON tasks.chat_events;
DROP POLICY IF EXISTS automation_fires_owner_reassign ON tasks.automation_fires;
DROP POLICY IF EXISTS template_deliveries_owner_reassign ON tasks.template_deliveries;
DROP POLICY IF EXISTS template_steps_owner_reassign ON tasks.template_steps;
DROP POLICY IF EXISTS templates_owner_reassign ON tasks.templates;
DROP POLICY IF EXISTS automations_owner_reassign ON tasks.automations;
DROP FUNCTION IF EXISTS tasks.reassign_automation(uuid, uuid);
DROP POLICY IF EXISTS automation_fires_owner_cancel ON tasks.automation_fires;
DROP POLICY IF EXISTS automations_owner_cancel ON tasks.automations;
DROP FUNCTION IF EXISTS tasks.cancel_pending_fires(uuid, text);
DROP POLICY IF EXISTS automations_delete ON tasks.automations;
DROP TRIGGER IF EXISTS tasks_own_template_update ON tasks.automations;
DROP TRIGGER IF EXISTS automations_arm ON tasks.automations;
DROP FUNCTION IF EXISTS tasks.arm_automation();
DROP FUNCTION IF EXISTS tasks.count_automation_fire(uuid, boolean);
DROP TRIGGER IF EXISTS tasks_own_template ON tasks.automations;
DROP TABLE IF EXISTS tasks.automation_opens;
DROP TRIGGER IF EXISTS automation_fires_record_open ON tasks.automation_fires;
DROP FUNCTION IF EXISTS tasks.record_automation_open();
DROP TABLE IF EXISTS tasks.automation_fires;
DROP POLICY IF EXISTS tasks_runner_owned_insert ON tasks.tasks;
DROP TABLE IF EXISTS tasks.automations;
DROP FUNCTION IF EXISTS tasks.automation_uses(uuid[]);
DROP FUNCTION IF EXISTS tasks.automation_template(uuid);
DROP FUNCTION IF EXISTS tasks.own_template();
DROP INDEX IF EXISTS tasks.tasks_open_key_idx;
DROP INDEX IF EXISTS tasks.tasks_worktree_writer;
DROP TRIGGER IF EXISTS tasks_keep_result ON tasks.tasks;
DROP FUNCTION IF EXISTS tasks.keep_result();
DROP TRIGGER IF EXISTS tasks_spread_taint ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_keep_grant ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_budget_notice ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_pause_reason_fill ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_clear_terminal_claim ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_paused_sweep ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_release_escrow ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_escrow_child ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_keep_parent ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_limit_child ON tasks.tasks;
DROP FUNCTION IF EXISTS tasks.spread_taint();
DROP FUNCTION IF EXISTS tasks.keep_grant();
DROP FUNCTION IF EXISTS tasks.budget_notice();
DROP FUNCTION IF EXISTS tasks.pause_reason_fill();
DROP FUNCTION IF EXISTS tasks.clear_terminal_claim();
DROP FUNCTION IF EXISTS tasks.paused_sweep();
DROP FUNCTION IF EXISTS tasks.release_escrow();
DROP FUNCTION IF EXISTS tasks.escrow_child();
DROP FUNCTION IF EXISTS tasks.allow_fits(text, text);
DROP FUNCTION IF EXISTS tasks.keep_parent();
DROP FUNCTION IF EXISTS tasks.limit_child();
DROP FUNCTION IF EXISTS tasks.open_child_count();

DROP TRIGGER IF EXISTS run_events_append_only ON tasks.run_events;
DROP TRIGGER IF EXISTS review_findings_guard ON tasks.review_findings;
DROP TRIGGER IF EXISTS runs_slot ON tasks.runs;
DROP TRIGGER IF EXISTS runs_follow ON tasks.runs;
DROP TRIGGER IF EXISTS runs_born ON tasks.runs;
DROP TRIGGER IF EXISTS runs_cap ON tasks.runs;
DROP TRIGGER IF EXISTS checks_append_only ON tasks.checks;
DROP TRIGGER IF EXISTS chat_events_parent_line ON tasks.chat_events;
DROP TRIGGER IF EXISTS chat_events_append_only ON tasks.chat_events;
DROP TRIGGER IF EXISTS task_events_append_only ON tasks.task_events;
DROP TRIGGER IF EXISTS tasks_run_slot ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_follow ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_runner_born ON tasks.tasks;
DROP TRIGGER IF EXISTS tasks_born ON tasks.tasks;
DROP FUNCTION IF EXISTS tasks.run_slot_check();
DROP FUNCTION IF EXISTS tasks.run_follow();
DROP FUNCTION IF EXISTS tasks.run_born();
DROP FUNCTION IF EXISTS tasks.release_runs(uuid, boolean);
DROP FUNCTION IF EXISTS tasks.wake_parents();
DROP FUNCTION IF EXISTS tasks.spawn_child(uuid, uuid, text, bigint);
DROP FUNCTION IF EXISTS tasks.end_task(uuid);
DROP FUNCTION IF EXISTS tasks.cap_run();
DROP FUNCTION IF EXISTS tasks.parent_line();
DROP FUNCTION IF EXISTS tasks.keep_event();
DROP FUNCTION IF EXISTS tasks.follow();
DROP FUNCTION IF EXISTS tasks.runner_born();
DROP FUNCTION IF EXISTS tasks.born();
DROP FUNCTION IF EXISTS tasks.guard_review_findings();
DROP TABLE IF EXISTS tasks.run_events;
DROP INDEX IF EXISTS tasks.runs_task_idx;
DROP TABLE IF EXISTS tasks.runs;
DROP TABLE IF EXISTS tasks.checks;
DROP TABLE IF EXISTS tasks.chat_events;
DROP TABLE IF EXISTS tasks.task_events;
DROP TABLE IF EXISTS tasks.review_findings;
ALTER TABLE tasks.tasks DROP COLUMN IF EXISTS pause_reason;
DROP TABLE IF EXISTS tasks.tasks;
DROP TABLE IF EXISTS tasks.template_deliveries;
DROP TABLE IF EXISTS tasks.template_steps;
DROP TABLE IF EXISTS tasks.templates;
