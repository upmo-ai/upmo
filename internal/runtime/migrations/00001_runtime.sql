-- +goose Up

-- task_sandboxes records which sandbox each task holds, so a restarted brain
-- can still release it. A null sandbox_id is a Create still in flight. task_id
-- names a tasks.tasks row with no foreign key, because nothing crosses a
-- schema. The row is not a work object: brain reads and releases it with no
-- person's access, so like the identity tables it stays outside row security,
-- and upmo_app may only fill the sandbox and its expiry, through
-- runtime.fill_task_sandbox. proxy_secret_hash is the SHA-256 of the proxy
-- secret brain generates and sends to sandboxd on Create. Brain inserts it
-- with the pending row; upmo_app may insert it but never read or update it.
-- Sandboxd proves it holds the secret when it binds the sandbox through
-- gateway.attach_sandbox_credential. ready_at is set only by
-- runtime.ready_task_sandbox, once clone, toolchain and probe pass.
CREATE TABLE runtime.task_sandboxes (
  task_id uuid PRIMARY KEY,
  sandbox_id text,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  proxy_secret_hash bytea,
  ready_at timestamptz,
  CONSTRAINT task_sandboxes_task_check CHECK (task_id <> '00000000-0000-0000-0000-000000000000'),
  CONSTRAINT task_sandboxes_sandbox_check CHECK (sandbox_id IS NULL OR (sandbox_id <> '' AND sandbox_id = btrim(sandbox_id))),
  CONSTRAINT task_sandboxes_proxy_secret_hash_check CHECK (proxy_secret_hash IS NULL OR octet_length(proxy_secret_hash) = 32),
  CONSTRAINT task_sandboxes_ready_check CHECK (ready_at IS NULL OR sandbox_id IS NOT NULL)
);

GRANT USAGE ON SCHEMA runtime TO upmo_app;
GRANT SELECT (task_id, sandbox_id, created_at, expires_at, ready_at) ON runtime.task_sandboxes TO upmo_app;
GRANT INSERT (task_id, sandbox_id, created_at, expires_at, proxy_secret_hash) ON runtime.task_sandboxes TO upmo_app;
GRANT UPDATE (expires_at) ON runtime.task_sandboxes TO upmo_app;
GRANT DELETE ON runtime.task_sandboxes TO upmo_app;

-- Fill records the sandbox a Create returned and its expiry. It sets
-- sandbox_id only while it is null, so a bound sandbox never changes, and it
-- never touches proxy_secret_hash. It matches the claim's hash, so a slow
-- Create from a dropped claim cannot fill the row a later claim made. A row
-- bound to another sandbox or another claim is left alone and the call
-- returns false.
-- +goose StatementBegin
CREATE FUNCTION runtime.fill_task_sandbox(task uuid, sandbox text, expires timestamptz, secret bytea)
RETURNS boolean
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  n bigint;
BEGIN
  IF sandbox IS NULL OR sandbox !~ '^[A-Za-z0-9._-]{1,64}$' THEN
    RAISE EXCEPTION 'runtime: invalid sandbox id' USING ERRCODE = '42501';
  END IF;
  IF secret IS NULL OR octet_length(secret) <> 32 THEN
    RAISE EXCEPTION 'runtime: invalid secret hash' USING ERRCODE = '42501';
  END IF;
  UPDATE runtime.task_sandboxes AS t
  SET expires_at = coalesce(expires, t.expires_at),
      sandbox_id = coalesce(t.sandbox_id, sandbox)
  WHERE t.task_id = task
    AND t.proxy_secret_hash = secret
    AND (t.sandbox_id IS NULL OR t.sandbox_id = sandbox);
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n = 1;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION runtime.fill_task_sandbox(uuid, text, timestamptz, bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION runtime.fill_task_sandbox(uuid, text, timestamptz, bytea) TO upmo_app;

-- drop_task_sandbox_claim drops the pending row only while it is this
-- claim's, matched by its hash, which upmo_app may not read.
-- +goose StatementBegin
CREATE FUNCTION runtime.drop_task_sandbox_claim(task uuid, secret bytea)
RETURNS boolean
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  n bigint;
BEGIN
  DELETE FROM runtime.task_sandboxes AS t
  WHERE t.task_id = task
    AND t.sandbox_id IS NULL
    AND t.proxy_secret_hash = secret;
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n = 1;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION runtime.drop_task_sandbox_claim(uuid, bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION runtime.drop_task_sandbox_claim(uuid, bytea) TO upmo_app;

-- drop_held_task_sandbox drops the row only while it holds this sandbox, so
-- a failed provisioning never drops the row another process made since.
-- +goose StatementBegin
CREATE FUNCTION runtime.drop_held_task_sandbox(task uuid, sandbox text)
RETURNS boolean
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  n bigint;
BEGIN
  DELETE FROM runtime.task_sandboxes AS t
  WHERE t.task_id = task
    AND t.sandbox_id = sandbox;
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n = 1;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION runtime.drop_held_task_sandbox(uuid, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION runtime.drop_held_task_sandbox(uuid, text) TO upmo_app;

-- ready_task_sandbox marks the row ready only while it holds this sandbox.
-- A repeat call keeps the first time.
-- +goose StatementBegin
CREATE FUNCTION runtime.ready_task_sandbox(task uuid, sandbox text)
RETURNS boolean
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  n bigint;
BEGIN
  UPDATE runtime.task_sandboxes AS t
  SET ready_at = coalesce(t.ready_at, now())
  WHERE t.task_id = task
    AND t.sandbox_id = sandbox;
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n = 1;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION runtime.ready_task_sandbox(uuid, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION runtime.ready_task_sandbox(uuid, text) TO upmo_app;

-- +goose Down

DROP FUNCTION IF EXISTS runtime.ready_task_sandbox(uuid, text);
DROP FUNCTION IF EXISTS runtime.drop_held_task_sandbox(uuid, text);
DROP FUNCTION IF EXISTS runtime.drop_task_sandbox_claim(uuid, bytea);
DROP FUNCTION IF EXISTS runtime.fill_task_sandbox(uuid, text, timestamptz, bytea);
DROP TABLE IF EXISTS runtime.task_sandboxes;
