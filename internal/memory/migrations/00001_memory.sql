-- +goose Up

CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE memory.profiles (
  user_id uuid PRIMARY KEY,
  body text NOT NULL,
  updated_at timestamptz NOT NULL
);

CREATE TABLE memory.subjects (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  user_id uuid NOT NULL,
  name text NOT NULL,
  aliases text[] NOT NULL DEFAULT '{}',
  identity_kind text,
  identity_id uuid,
  created_at timestamptz NOT NULL,
  CONSTRAINT subjects_name_check CHECK (name <> ''),
  CONSTRAINT subjects_identity_check CHECK (
    (identity_kind IS NULL AND identity_id IS NULL)
    OR (identity_kind IN ('person', 'team') AND identity_id IS NOT NULL)
  ),
  CONSTRAINT subjects_user_id_id_unique UNIQUE (user_id, id)
);

CREATE UNIQUE INDEX subjects_identity_once ON memory.subjects (user_id, identity_id)
  WHERE identity_id IS NOT NULL;
CREATE UNIQUE INDEX subjects_name_once ON memory.subjects (user_id, lower(name))
  WHERE identity_id IS NULL;

CREATE TABLE memory.facts (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  user_id uuid NOT NULL,
  trust text NOT NULL,
  claim text NOT NULL,
  claim_tsv tsvector GENERATED ALWAYS AS (to_tsvector('english', claim)) STORED,
  claim_hash bytea NOT NULL,
  valid_from timestamptz NOT NULL,
  invalid_at timestamptz,
  superseded_by uuid,
  last_confirmed_at timestamptz NOT NULL,
  embedding halfvec(1024),
  embedding_model text NOT NULL DEFAULT '',
  source_kind text NOT NULL,
  source_id uuid NOT NULL,
  source_seq int NOT NULL,
  created_at timestamptz NOT NULL,
  subject_id uuid,
  attribute text NOT NULL DEFAULT '',
  many boolean NOT NULL DEFAULT false,
  CONSTRAINT facts_trust_check CHECK (trust IN ('user', 'admin', 'tool', 'web', 'document')),
  CONSTRAINT facts_claim_check CHECK (claim <> ''),
  CONSTRAINT facts_hash_check CHECK (octet_length(claim_hash) = 32),
  CONSTRAINT facts_source_check CHECK (source_kind <> '' AND source_seq >= 0),
  CONSTRAINT facts_span_check CHECK (invalid_at IS NULL OR invalid_at >= valid_from),
  CONSTRAINT facts_supersede_check CHECK (
    superseded_by IS NULL
    OR (superseded_by <> id AND invalid_at IS NOT NULL)
  ),
  CONSTRAINT facts_embed_pair_check CHECK (
    (embedding IS NULL AND embedding_model = '')
    OR (embedding IS NOT NULL AND embedding_model <> '')
  ),
  CONSTRAINT facts_key_check CHECK (
    (subject_id IS NULL AND attribute = '' AND NOT many)
    OR (subject_id IS NOT NULL AND attribute <> '')
  ),
  CONSTRAINT facts_subject_fk FOREIGN KEY (user_id, subject_id)
    REFERENCES memory.subjects (user_id, id),
  CONSTRAINT facts_superseded_by_fk FOREIGN KEY (superseded_by) REFERENCES memory.facts (id)
);

CREATE UNIQUE INDEX facts_active_hash ON memory.facts (user_id, claim_hash) WHERE invalid_at IS NULL;
CREATE UNIQUE INDEX facts_one_current ON memory.facts (user_id, subject_id, attribute)
  WHERE invalid_at IS NULL AND subject_id IS NOT NULL AND NOT many;

CREATE INDEX facts_person ON memory.facts (user_id);

CREATE INDEX facts_embedding_hnsw ON memory.facts USING hnsw (embedding halfvec_cosine_ops);

CREATE INDEX facts_claim_fts ON memory.facts USING gin (claim_tsv);

CREATE TABLE memory.fact_vectors_next (
  fact_id uuid PRIMARY KEY REFERENCES memory.facts (id) ON DELETE CASCADE,
  embedding halfvec(1024) NOT NULL
);

CREATE TABLE memory.extracts (
  user_id uuid NOT NULL,
  source_kind text NOT NULL,
  source_id uuid NOT NULL,
  source_seq int NOT NULL,
  created_at timestamptz NOT NULL,
  PRIMARY KEY (user_id, source_kind, source_id, source_seq),
  CONSTRAINT extracts_source_check CHECK (source_kind <> '' AND source_seq >= 0)
);

-- +goose StatementBegin
CREATE FUNCTION memory.one_embedding_model()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  IF NEW.embedding IS NULL THEN
    RETURN NEW;
  END IF;
  IF NEW.embedding_model IS DISTINCT FROM (SELECT model FROM identity.embedding_model()) THEN
    RAISE EXCEPTION 'mixed embedding_model' USING CONSTRAINT = 'one_embedding_model';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER facts_one_embedding_model
BEFORE INSERT OR UPDATE OF embedding, embedding_model ON memory.facts
FOR EACH ROW
EXECUTE FUNCTION memory.one_embedding_model();

ALTER TABLE memory.profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory.profiles FORCE ROW LEVEL SECURITY;
ALTER TABLE memory.subjects ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory.subjects FORCE ROW LEVEL SECURITY;
ALTER TABLE memory.facts ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory.facts FORCE ROW LEVEL SECURITY;
ALTER TABLE memory.extracts ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory.extracts FORCE ROW LEVEL SECURITY;
ALTER TABLE memory.fact_vectors_next ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory.fact_vectors_next FORCE ROW LEVEL SECURITY;

CREATE POLICY profiles_own ON memory.profiles
  USING (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY facts_own ON memory.facts
  USING (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY subjects_own ON memory.subjects
  USING (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

CREATE POLICY extracts_own ON memory.extracts
  USING (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
  WITH CHECK (user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid);

GRANT USAGE ON SCHEMA memory TO upmo_app;
GRANT SELECT, INSERT ON memory.profiles TO upmo_app;
GRANT UPDATE (body, updated_at) ON memory.profiles TO upmo_app;
GRANT SELECT, INSERT ON memory.subjects TO upmo_app;
GRANT UPDATE (name, aliases) ON memory.subjects TO upmo_app;
GRANT SELECT, INSERT ON memory.facts TO upmo_app;
GRANT UPDATE (invalid_at, superseded_by, last_confirmed_at, embedding, embedding_model) ON memory.facts TO upmo_app;
GRANT SELECT, INSERT ON memory.extracts TO upmo_app;
GRANT EXECUTE ON FUNCTION memory.one_embedding_model() TO upmo_app;
REVOKE ALL ON FUNCTION memory.one_embedding_model() FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION memory.erase(p_user uuid, p_task uuid)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
  IF p_user IS NULL THEN
    RAISE EXCEPTION 'memory: erase user';
  END IF;
  IF pg_catalog.current_setting('upmo.user_id', true) IS DISTINCT FROM p_user::text THEN
    RAISE EXCEPTION 'memory: erase';
  END IF;

  IF p_task IS NULL THEN
    UPDATE memory.facts
    SET superseded_by = NULL
    WHERE user_id = p_user;

    DELETE FROM memory.facts
    WHERE user_id = p_user;

    DELETE FROM memory.subjects
    WHERE user_id = p_user;

    DELETE FROM memory.profiles
    WHERE user_id = p_user;

    DELETE FROM memory.extracts
    WHERE user_id = p_user;
  ELSE
    UPDATE memory.facts AS fact
    SET superseded_by = NULL
    WHERE fact.user_id = p_user
      AND EXISTS (
        SELECT 1
        FROM memory.facts AS superseding
        WHERE superseding.id = fact.superseded_by
          AND superseding.user_id = p_user
          AND superseding.source_id = p_task
      );

    DELETE FROM memory.facts
    WHERE user_id = p_user
      AND source_id = p_task;

    DELETE FROM memory.extracts
    WHERE user_id = p_user
      AND source_id = p_task;

  END IF;
END;
$$;
-- +goose StatementEnd

GRANT EXECUTE ON FUNCTION memory.erase(uuid, uuid) TO upmo_app;
REVOKE ALL ON FUNCTION memory.erase(uuid, uuid) FROM PUBLIC;

-- +goose Down

DROP FUNCTION IF EXISTS memory.erase(uuid, uuid);
DROP TABLE IF EXISTS memory.extracts;
DROP TABLE IF EXISTS memory.fact_vectors_next;
DROP TABLE IF EXISTS memory.facts;
DROP TABLE IF EXISTS memory.subjects;
DROP TABLE IF EXISTS memory.profiles;
DROP FUNCTION IF EXISTS memory.one_embedding_model();
