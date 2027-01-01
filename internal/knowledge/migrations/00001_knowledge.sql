-- +goose Up

CREATE EXTENSION IF NOT EXISTS vector;
-- btree_gin lets the full-text index lead with the folder column, so a
-- folder-scoped search scans one index instead of rechecking every hit.
CREATE EXTENSION IF NOT EXISTS btree_gin;

CREATE TABLE knowledge.folders (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  object_type text NOT NULL DEFAULT 'folder',
  owner_user_id uuid NOT NULL,
  visibility text NOT NULL,
  visibility_team_id uuid,
  name text NOT NULL,
  CONSTRAINT folders_type_check CHECK (object_type = 'folder'),
  CONSTRAINT folders_name_check CHECK (name <> ''),
  CONSTRAINT folders_visibility_check CHECK (
    (visibility IN ('private', 'everyone') AND visibility_team_id IS NULL)
    OR (visibility = 'team' AND visibility_team_id IS NOT NULL)
  )
);

CREATE TABLE knowledge.sources (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  folder_id uuid NOT NULL REFERENCES knowledge.folders (id) ON DELETE CASCADE,
  title text NOT NULL,
  body text NOT NULL,
  sha256 bytea NOT NULL,
  revision int NOT NULL DEFAULT 0,
  updated_at timestamptz NOT NULL,
  kind text NOT NULL DEFAULT 'markdown',
  source_ref text NOT NULL DEFAULT '',
  provenance text NOT NULL DEFAULT 'curated',
  status text NOT NULL DEFAULT 'ready',
  error text NOT NULL DEFAULT '',
  blob_key text NOT NULL DEFAULT '',
  language regconfig NOT NULL DEFAULT 'pg_catalog.simple'::regconfig,
  -- The enrichment run that owns an indexing source; a stored id outlives
  -- retries and restarts, which the row version does not.
  enrich_run uuid,
  CONSTRAINT sources_title_check CHECK (title <> ''),
  CONSTRAINT sources_sha_check CHECK (octet_length(sha256) = 32),
  CONSTRAINT sources_revision_check CHECK (revision >= 0),
  CONSTRAINT sources_kind_check CHECK (kind IN ('markdown', 'file', 'url', 'clip')),
  CONSTRAINT sources_provenance_check CHECK (provenance IN ('curated', 'web')),
  CONSTRAINT sources_status_check CHECK (status IN ('pending', 'ready', 'indexing', 'failed')),
  CONSTRAINT sources_run_check CHECK ((status = 'indexing') = (enrich_run IS NOT NULL)),
  -- Lets chunks pin their folder to the same row as their source, so a
  -- chunk can never claim a folder its source is not in.
  CONSTRAINT sources_id_folder_unique UNIQUE (id, folder_id)
);

CREATE INDEX sources_folder ON knowledge.sources (folder_id);
CREATE UNIQUE INDEX sources_clip_ref
  ON knowledge.sources (source_ref)
  WHERE kind = 'clip' AND source_ref <> '';

CREATE TABLE knowledge.chunks (
  source_id uuid NOT NULL REFERENCES knowledge.sources (id) ON DELETE CASCADE,
  -- A chunk's folder must match its source's folder; the folder cascade
  -- still holds through sources, which cascade to their chunks.
  folder_id uuid NOT NULL,
  revision int NOT NULL,
  seq int NOT NULL,
  body text NOT NULL,
  context_prefix text NOT NULL DEFAULT '',
  trust text NOT NULL DEFAULT 'document',
  embedding halfvec(1024),
  embedding_model text NOT NULL DEFAULT '',
  heading_path text NOT NULL DEFAULT '',
  language regconfig NOT NULL DEFAULT 'pg_catalog.simple'::regconfig,
  body_tsv tsvector GENERATED ALWAYS AS (
    to_tsvector(language, body || E'\n' || heading_path)
  ) STORED,
  prefix_tsv tsvector GENERATED ALWAYS AS (
    to_tsvector(language, context_prefix)
  ) STORED,
  PRIMARY KEY (source_id, revision, seq),
  CONSTRAINT chunks_body_check CHECK (body <> ''),
  CONSTRAINT chunks_prefix_check CHECK (octet_length(context_prefix) <= 800),
  CONSTRAINT chunks_trust_check CHECK (trust = 'document'),
  CONSTRAINT chunks_revision_check CHECK (revision > 0 AND seq >= 0),
  CONSTRAINT chunks_embed_pair_check CHECK (
    (embedding IS NULL AND embedding_model = '')
    OR (embedding IS NOT NULL AND embedding_model <> '')
  ),
  CONSTRAINT chunks_source_folder_fk
    FOREIGN KEY (source_id, folder_id)
    REFERENCES knowledge.sources (id, folder_id)
    ON DELETE CASCADE
);

-- The folder column leads the text index: folder-scoped full-text search
-- filters by folder and matches body_tsv in one bitmap index scan.
CREATE INDEX chunks_body_fts ON knowledge.chunks USING gin (folder_id, body_tsv);
-- prefix_tsv has no @@ query of its own (Lexical only ranks with it), so it
-- carries no index.
CREATE INDEX chunks_embedding_hnsw
  ON knowledge.chunks USING hnsw (embedding halfvec_cosine_ops);
-- Vector search counts and scans one scope of folders; a btree can stop at the count's cap.
CREATE INDEX chunks_folder ON knowledge.chunks (folder_id);

CREATE TABLE knowledge.chunk_vectors_next (
  source_id uuid NOT NULL,
  revision int NOT NULL,
  seq int NOT NULL,
  embedding halfvec(1024) NOT NULL,
  -- The prefix the vector was made with. A chunk whose prefix has changed
  -- since then needs a new vector.
  context_prefix text NOT NULL DEFAULT '',
  PRIMARY KEY (source_id, revision, seq),
  FOREIGN KEY (source_id, revision, seq)
    REFERENCES knowledge.chunks (source_id, revision, seq)
    ON DELETE CASCADE
);

-- +goose StatementBegin
CREATE FUNCTION knowledge.one_embedding_model()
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

CREATE TRIGGER chunks_one_embedding_model
BEFORE INSERT OR UPDATE OF embedding, embedding_model ON knowledge.chunks
FOR EACH ROW
EXECUTE FUNCTION knowledge.one_embedding_model();

ALTER TABLE knowledge.sources ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge.sources FORCE ROW LEVEL SECURITY;
ALTER TABLE knowledge.chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge.chunks FORCE ROW LEVEL SECURITY;
ALTER TABLE knowledge.chunk_vectors_next ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge.chunk_vectors_next FORCE ROW LEVEL SECURITY;

CREATE POLICY sources_select ON knowledge.sources
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM knowledge.folders AS folder
    WHERE folder.id = folder_id
      AND identity.may('view', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY sources_insert ON knowledge.sources
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM knowledge.folders AS folder
    WHERE folder.id = folder_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY sources_update ON knowledge.sources
  FOR UPDATE
  USING (EXISTS (
    SELECT 1 FROM knowledge.folders AS folder
    WHERE folder.id = folder_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM knowledge.folders AS folder
    WHERE folder.id = folder_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY sources_delete ON knowledge.sources
  FOR DELETE
  USING (EXISTS (
    SELECT 1 FROM knowledge.folders AS folder
    WHERE folder.id = folder_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY chunks_select ON knowledge.chunks
  FOR SELECT
  USING (EXISTS (
    SELECT 1
    FROM knowledge.sources AS source
    JOIN knowledge.folders AS folder ON folder.id = source.folder_id
    WHERE source.id = source_id
      AND identity.may('view', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY chunks_insert ON knowledge.chunks
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1
    FROM knowledge.sources AS source
    JOIN knowledge.folders AS folder ON folder.id = source.folder_id
    WHERE source.id = source_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY chunks_update ON knowledge.chunks
  FOR UPDATE
  USING (EXISTS (
    SELECT 1
    FROM knowledge.sources AS source
    JOIN knowledge.folders AS folder ON folder.id = source.folder_id
    WHERE source.id = source_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ))
  WITH CHECK (EXISTS (
    SELECT 1
    FROM knowledge.sources AS source
    JOIN knowledge.folders AS folder ON folder.id = source.folder_id
    WHERE source.id = source_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

CREATE POLICY chunks_delete ON knowledge.chunks
  FOR DELETE
  USING (EXISTS (
    SELECT 1
    FROM knowledge.sources AS source
    JOIN knowledge.folders AS folder ON folder.id = source.folder_id
    WHERE source.id = source_id
      AND identity.may('edit', folder.object_type, folder.owner_user_id, folder.visibility, folder.visibility_team_id, folder.id)
  ));

-- Ends one enrichment run and nothing else. Row security is forced on
-- sources, so it runs as the owner: the ending must work after the person
-- lost access, and it returns nothing, so it tells no caller what exists.
-- +goose StatementBegin
CREATE FUNCTION knowledge.finish_enrichment(p_source uuid, p_run uuid) RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
  UPDATE knowledge.sources SET status = 'ready', enrich_run = NULL
  WHERE id = p_source AND enrich_run = p_run AND status = 'indexing';
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION knowledge.finish_enrichment(uuid, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION knowledge.finish_enrichment(uuid, uuid) TO upmo_app;

GRANT USAGE ON SCHEMA knowledge TO upmo_app;
GRANT SELECT, INSERT, DELETE ON knowledge.sources TO upmo_app;
GRANT UPDATE (title, body, sha256, revision, updated_at, kind, source_ref, provenance, status, error, blob_key, language, enrich_run)
  ON knowledge.sources TO upmo_app;
GRANT SELECT, INSERT, DELETE ON knowledge.chunks TO upmo_app;
-- The enrichment write changes a chunk's prefix and vector, nothing else.
GRANT UPDATE (context_prefix, embedding, embedding_model) ON knowledge.chunks TO upmo_app;
GRANT EXECUTE ON FUNCTION knowledge.one_embedding_model() TO upmo_app;
REVOKE ALL ON FUNCTION knowledge.one_embedding_model() FROM PUBLIC;

SELECT identity.protect('knowledge.folders');

-- +goose Down

DROP TRIGGER IF EXISTS chunks_one_embedding_model ON knowledge.chunks;
DROP FUNCTION IF EXISTS knowledge.one_embedding_model();
DROP FUNCTION IF EXISTS knowledge.finish_enrichment(uuid, uuid);
DROP TABLE IF EXISTS knowledge.chunk_vectors_next;
DROP TABLE IF EXISTS knowledge.chunks;
DROP TABLE IF EXISTS knowledge.sources;
DROP TABLE IF EXISTS knowledge.folders;
