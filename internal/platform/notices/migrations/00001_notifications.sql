-- +goose Up

GRANT USAGE ON SCHEMA notices TO upmo_app;

CREATE TABLE notices.notifications (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  user_id uuid NOT NULL,
  kind text NOT NULL,
  title text NOT NULL,
  task_id uuid NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  dismissed_at timestamptz NULL,
  CONSTRAINT notifications_kind_check CHECK (kind IN ('proposal', 'question', 'finished', 'failed', 'limit_near', 'limit_reached', 'paused')),
  CONSTRAINT notifications_title_check CHECK (title <> ''),
  CONSTRAINT notifications_proposal_task_check CHECK (kind <> 'proposal' OR task_id IS NULL)
);

CREATE INDEX notifications_user_created ON notices.notifications (user_id, created_at DESC);
-- The list reads only what is not dismissed.
CREATE INDEX notifications_user_live
  ON notices.notifications (user_id, created_at DESC)
  WHERE dismissed_at IS NULL;
-- A task has at most one paused notice its owner has not dismissed.
CREATE UNIQUE INDEX notifications_one_paused
  ON notices.notifications (user_id, task_id)
  WHERE kind = 'paused' AND dismissed_at IS NULL;

ALTER TABLE notices.notifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE notices.notifications FORCE ROW LEVEL SECURITY;

CREATE POLICY notifications_own ON notices.notifications
  USING (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

GRANT SELECT, INSERT ON notices.notifications TO upmo_app;
-- A person dismisses a notification and changes nothing else about it. The
-- own-rows policy still decides which rows that is.
GRANT UPDATE (dismissed_at) ON notices.notifications TO upmo_app;

-- A new or dismissed notification wakes its person's account streams. The
-- payload holds the person's id alone, and a rollback wakes nobody.
-- +goose StatementBegin
CREATE FUNCTION notices.account_notify()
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

CREATE TRIGGER notifications_account_notify
  AFTER INSERT OR UPDATE OF dismissed_at ON notices.notifications
  FOR EACH ROW
  EXECUTE FUNCTION notices.account_notify();
REVOKE ALL ON notices.goose_db_version FROM upmo_app;

-- The gateway tells settings managers about an unpriced model. It may write a
-- notice only for a person identity.settings_manager_ids() returns, and reads
-- none back.
-- +goose StatementBegin
CREATE FUNCTION notices.insert_for_manager(target uuid, kind text, title text)
RETURNS uuid
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  v_id uuid;
  v_prev text := current_setting('upmo.user_id', true);
BEGIN
  IF target IS NULL OR NOT EXISTS (
    SELECT 1 FROM identity.settings_manager_ids() AS m(id) WHERE m.id = target
  ) THEN
    RAISE EXCEPTION 'notices: not a settings manager' USING ERRCODE = '42501';
  END IF;
  PERFORM set_config('upmo.user_id', target::text, true);
  INSERT INTO notices.notifications (user_id, kind, title)
  VALUES (target, insert_for_manager.kind, insert_for_manager.title)
  RETURNING id INTO v_id;
  PERFORM set_config('upmo.user_id', COALESCE(v_prev, ''), true);
  RETURN v_id;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION notices.insert_for_manager(uuid, text, text) FROM PUBLIC;
GRANT USAGE ON SCHEMA notices TO upmo_gateway;
GRANT EXECUTE ON FUNCTION notices.insert_for_manager(uuid, text, text) TO upmo_gateway;

-- A task's owner hears when it finishes, fails or pauses, whichever role or
-- code path changes it. It reads OLD and NEW only. The owner's own Fail task
-- sets upmo.task_failed_by_person and gets no notice; an end never does.
-- +goose StatementBegin
CREATE FUNCTION notices.task_notice()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  v_kind text;
  v_task uuid;
  v_prev text := current_setting('upmo.user_id', true);
BEGIN
  IF NEW.parent_id IS NULL AND NEW.status IS DISTINCT FROM OLD.status AND NEW.status = 'Done' THEN
    v_kind := 'finished';
    v_task := NEW.id;
  ELSIF NEW.parent_id IS NULL AND NEW.status IS DISTINCT FROM OLD.status AND NEW.status = 'Failed' THEN
    IF current_setting('upmo.task_failed_by_person', true) = NEW.id::text
       AND v_prev = NEW.owner_user_id::text THEN
      RETURN NULL;
    END IF;
    v_kind := 'failed';
    v_task := NEW.id;
  ELSIF OLD.pause_reason IS NULL AND NEW.pause_reason IN ('budget', 'limit')
        AND NEW.status NOT IN ('Done', 'Failed') THEN
    -- A paused subtask holds up its parent, so the notice opens the parent.
    v_kind := 'paused';
    v_task := COALESCE(NEW.parent_id, NEW.id);
  ELSE
    RETURN NULL;
  END IF;
  -- The own-rows policy is forced, so the insert runs as the owner.
  PERFORM set_config('upmo.user_id', NEW.owner_user_id::text, true);
  INSERT INTO notices.notifications (user_id, kind, title, task_id)
  VALUES (NEW.owner_user_id, v_kind, NEW.goal, v_task)
  ON CONFLICT DO NOTHING;
  PERFORM set_config('upmo.user_id', COALESCE(v_prev, ''), true);
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION notices.task_notice() FROM PUBLIC;

-- paused is in the list: the BEFORE trigger that sets pause_reason is not
-- seen by UPDATE OF. Rigs without tasks migrate notices too.
-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('tasks.tasks') IS NOT NULL THEN
    CREATE TRIGGER tasks_task_notice
      AFTER UPDATE OF status, paused, pause_reason ON tasks.tasks
      FOR EACH ROW
      EXECUTE FUNCTION notices.task_notice();
  END IF;
END;
$$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION IF EXISTS notices.task_notice() CASCADE;

DROP FUNCTION IF EXISTS notices.insert_for_manager(uuid, text, text);
DROP TRIGGER IF EXISTS notifications_account_notify ON notices.notifications;
DROP FUNCTION IF EXISTS notices.account_notify();
DROP TABLE IF EXISTS notices.notifications;
REVOKE USAGE ON SCHEMA notices FROM upmo_app;
