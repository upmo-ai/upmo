-- +goose Up

-- +goose StatementBegin
DO $$
BEGIN
  CREATE ROLE upmo_app NOLOGIN;
EXCEPTION
  WHEN duplicate_object THEN NULL;
  WHEN unique_violation THEN NULL;
END
$$;
-- +goose StatementEnd

CREATE TABLE gateway.provider_accounts (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_user_id uuid,
  visibility text NOT NULL DEFAULT 'private',
  team_ids uuid[] NOT NULL DEFAULT '{}',
  name text NOT NULL,
  provider text NOT NULL DEFAULT '',
  adapter text NOT NULL,
  credential_ref text NOT NULL,
  plan_kind text NOT NULL,
  house boolean NOT NULL,
  base_url text NOT NULL DEFAULT '',
  status text NOT NULL DEFAULT 'Not connected',
  checked_at timestamptz,
  -- When the call behind the stored status started. A slower, older call
  -- never overwrites the outcome of a newer one.
  status_started_at timestamptz,
  enabled boolean NOT NULL DEFAULT true,
  key_hint text NOT NULL DEFAULT '',
  key_changed_at timestamptz,
  key_changed_by uuid,
  notified_causes text[] NOT NULL DEFAULT '{}',
  pricing_provider text NOT NULL DEFAULT '',
  pricing_models jsonb NOT NULL DEFAULT '{}'::jsonb,
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT provider_accounts_adapter_check CHECK (adapter <> ''),
  CONSTRAINT provider_accounts_ref_check CHECK (credential_ref <> ''),
  CONSTRAINT provider_accounts_plan_check CHECK (plan_kind IN ('metered', 'subscription', 'local')),
  CONSTRAINT provider_accounts_status_check CHECK (
    status IN ('Not connected', 'Connected', 'Rate limited', 'Key rejected', 'Offline')
  ),
  CONSTRAINT provider_accounts_provider_check CHECK (char_length(provider) <= 60),
  CONSTRAINT provider_accounts_key_hint_check CHECK (char_length(key_hint) <= 4),
  CONSTRAINT provider_accounts_pricing_provider_check
    CHECK (pricing_provider = '' OR pricing_provider ~ '^[a-z0-9][a-z0-9_-]*$'),
  CONSTRAINT provider_accounts_pricing_models_check
    CHECK (
      jsonb_typeof(pricing_models) = 'object'
      AND octet_length(pricing_models::text) <= 65536
      AND NOT jsonb_path_exists(pricing_models, 'strict $.* ? (@.type() != "string")')
      AND jsonb_array_length(jsonb_path_query_array(pricing_models, '$.*')) <= 2000
    ),
  CONSTRAINT provider_accounts_visibility_check CHECK (visibility IN ('private', 'team', 'everyone')),
  CONSTRAINT provider_accounts_team_ids_check CHECK ((visibility = 'team') = (cardinality(team_ids) > 0)),
  CONSTRAINT provider_accounts_house_owner_check CHECK (house = (owner_user_id IS NULL)),
  CONSTRAINT provider_accounts_house_visibility_check CHECK (NOT house OR visibility = 'everyone')
);

CREATE UNIQUE INDEX provider_accounts_owner_name_private
  ON gateway.provider_accounts (owner_user_id, name)
  WHERE visibility = 'private';
CREATE UNIQUE INDEX provider_accounts_owner_name_shared
  ON gateway.provider_accounts (name)
  WHERE visibility <> 'private';
CREATE UNIQUE INDEX provider_accounts_ref
  ON gateway.provider_accounts (credential_ref)
  WHERE NOT house;
CREATE INDEX provider_accounts_team_ids ON gateway.provider_accounts USING gin (team_ids);

CREATE TABLE gateway.provider_models (
  account_id uuid NOT NULL REFERENCES gateway.provider_accounts (id) ON DELETE CASCADE,
  model text NOT NULL,
  position int NOT NULL,
  listed boolean NOT NULL DEFAULT true,
  misses int NOT NULL DEFAULT 0,
  retired boolean NOT NULL DEFAULT false,
  PRIMARY KEY (account_id, model),
  CONSTRAINT provider_models_model_check CHECK (char_length(model) BETWEEN 1 AND 120),
  CONSTRAINT provider_models_position_check CHECK (position > 0),
  CONSTRAINT provider_models_misses_check CHECK (misses >= 0)
);

CREATE UNIQUE INDEX provider_models_position ON gateway.provider_models (account_id, position);

-- A provider key: the payload sealed under its own data key (ciphertext,
-- nonce), and that data key wrapped by the master key key_id names
-- (wrapped_key, wrap_nonce). Only the worker holds a master key.
CREATE TABLE gateway.credentials (
  ref text PRIMARY KEY,
  ciphertext bytea NOT NULL,
  nonce bytea NOT NULL,
  key_id text NOT NULL,
  wrapped_key bytea NOT NULL,
  wrap_nonce bytea NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT credentials_ref_check CHECK (ref ~ '^[A-Za-z0-9_]+$'),
  CONSTRAINT credentials_nonce_check CHECK (octet_length(nonce) = 12),
  CONSTRAINT credentials_wrap_nonce_check CHECK (octet_length(wrap_nonce) = 12),
  CONSTRAINT credentials_key_id_check CHECK (key_id ~ '^[A-Za-z0-9_]{1,32}$')
);

-- Discovered models from the latest successful probe of a provider account.
-- At most 2,000 rows are stored per account (lists beyond that are refused).
CREATE TABLE gateway.account_models_seen (
  account_id uuid NOT NULL REFERENCES gateway.provider_accounts (id) ON DELETE CASCADE,
  model_id text NOT NULL,
  position int NOT NULL,
  display_name text NOT NULL DEFAULT '',
  created text NOT NULL DEFAULT '',
  context_length int,
  pricing jsonb,
  modalities jsonb,
  seen_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (account_id, model_id),
  CONSTRAINT account_models_seen_model_id_check CHECK (char_length(model_id) BETWEEN 1 AND 120),
  CONSTRAINT account_models_seen_position_check CHECK (position > 0 AND position <= 2000),
  CONSTRAINT account_models_seen_context_length_check CHECK (context_length IS NULL OR context_length >= 0)
);

CREATE UNIQUE INDEX account_models_seen_position ON gateway.account_models_seen (account_id, position);

-- Per-account, per-model price overrides (in integer micro-USD per million
-- tokens). Survives daily catalog refreshes; only settings:manage users may
-- insert, update, or delete rows, even on private accounts.
CREATE TABLE gateway.price_overrides (
  account_id uuid NOT NULL REFERENCES gateway.provider_accounts (id) ON DELETE CASCADE,
  model text NOT NULL,
  input_micro_usd_per_mtok bigint CHECK (input_micro_usd_per_mtok IS NULL OR (input_micro_usd_per_mtok >= 0 AND input_micro_usd_per_mtok <= 10000000000)),
  output_micro_usd_per_mtok bigint CHECK (output_micro_usd_per_mtok IS NULL OR (output_micro_usd_per_mtok >= 0 AND output_micro_usd_per_mtok <= 10000000000)),
  cache_read_micro_usd_per_mtok bigint CHECK (cache_read_micro_usd_per_mtok IS NULL OR (cache_read_micro_usd_per_mtok >= 0 AND cache_read_micro_usd_per_mtok <= 10000000000)),
  cache_write_micro_usd_per_mtok bigint CHECK (cache_write_micro_usd_per_mtok IS NULL OR (cache_write_micro_usd_per_mtok >= 0 AND cache_write_micro_usd_per_mtok <= 10000000000)),
  updated_by uuid NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (account_id, model),
  CONSTRAINT price_overrides_model_check CHECK (char_length(model) BETWEEN 1 AND 120)
);

CREATE TABLE gateway.routes (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_user_id uuid,
  visibility text NOT NULL DEFAULT 'everyone',
  team_ids uuid[] NOT NULL DEFAULT '{}',
  installed boolean NOT NULL DEFAULT false,
  name text NOT NULL,
  capability text NOT NULL,
  decision text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT routes_capability_check CHECK (capability IN ('chat', 'stream', 'embed', 'decide')),
  CONSTRAINT routes_decision_check CHECK (
    (capability = 'decide' AND decision IN ('choice', 'yesno'))
    OR (capability <> 'decide' AND decision = '')
  ),
  CONSTRAINT routes_visibility_check CHECK (visibility IN ('private', 'team', 'everyone')),
  CONSTRAINT routes_team_ids_check CHECK ((visibility = 'team') = (cardinality(team_ids) > 0)),
  CONSTRAINT routes_installed_owner_check CHECK (installed = (owner_user_id IS NULL)),
  CONSTRAINT routes_installed_visibility_check CHECK (NOT installed OR visibility = 'everyone')
);

CREATE UNIQUE INDEX routes_private_name_uidx
  ON gateway.routes (owner_user_id, name)
  WHERE visibility = 'private';
CREATE UNIQUE INDEX routes_shared_name_uidx
  ON gateway.routes (name)
  WHERE visibility <> 'private';
CREATE INDEX routes_team_ids ON gateway.routes USING gin (team_ids);

CREATE TABLE gateway.route_links (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  route_id uuid NOT NULL REFERENCES gateway.routes (id) ON DELETE CASCADE,
  position int NOT NULL,
  provider_account_id uuid NOT NULL REFERENCES gateway.provider_accounts (id),
  model text NOT NULL,
  weight int NOT NULL DEFAULT 1,
  retry_budget int NOT NULL DEFAULT 1,
  required_capabilities text[] NOT NULL DEFAULT '{}',
  CONSTRAINT route_links_position_check CHECK (position > 0),
  CONSTRAINT route_links_model_check CHECK (model <> ''),
  CONSTRAINT route_links_weight_check CHECK (weight > 0),
  CONSTRAINT route_links_retry_check CHECK (retry_budget >= 0)
);

CREATE UNIQUE INDEX route_links_position ON gateway.route_links (route_id, position);

CREATE TABLE gateway.tool_bundles (
  name text PRIMARY KEY,
  CONSTRAINT tool_bundles_name_check CHECK (name <> '')
);

CREATE TABLE gateway.tool_bundle_tools (
  bundle text NOT NULL REFERENCES gateway.tool_bundles (name) ON DELETE CASCADE,
  tool_name text NOT NULL,
  position int NOT NULL,
  PRIMARY KEY (bundle, tool_name),
  CONSTRAINT tool_bundle_tools_name_check CHECK (tool_name <> ''),
  CONSTRAINT tool_bundle_tools_position_check CHECK (position > 0)
);

CREATE UNIQUE INDEX tool_bundle_tools_position ON gateway.tool_bundle_tools (bundle, position);

-- vendor is the picker vendor key (e.g. 'anthropic', 'openai'). An empty
-- vendor ('') is the model-only fallback row used for vendors models.dev
-- does not know.
CREATE TABLE gateway.prices (
  vendor text NOT NULL DEFAULT '',
  model text NOT NULL,
  version text NOT NULL,
  kind text NOT NULL DEFAULT 'chat',
  inputs text[] NOT NULL DEFAULT '{text}',
  outputs text[] NOT NULL DEFAULT '{text}',
  input_usd_per_mtok numeric,
  output_usd_per_mtok numeric,
  cache_read_usd_per_mtok numeric,
  cache_write_usd_per_mtok numeric,
  max_output int,
  reasoning boolean NOT NULL DEFAULT false,
  lifecycle text NOT NULL DEFAULT '',
  retires_at date,
  capabilities text[] NOT NULL DEFAULT '{}',
  context_window int NOT NULL DEFAULT 128000,
  PRIMARY KEY (vendor, model),
  CONSTRAINT prices_model_check CHECK (model <> ''),
  CONSTRAINT prices_version_check CHECK (version <> ''),
  CONSTRAINT prices_kind_check CHECK (kind IN ('chat', 'embedding', 'image', 'rerank')),
  CONSTRAINT prices_inputs_check CHECK (inputs <@ ARRAY['text', 'image', 'audio', 'file']::text[]),
  CONSTRAINT prices_outputs_check CHECK (outputs <@ ARRAY['text', 'image', 'audio']::text[]),
  CONSTRAINT prices_max_output_check CHECK (max_output IS NULL OR max_output > 0),
  CONSTRAINT prices_lifecycle_check CHECK (lifecycle IN ('', 'active', 'alpha', 'beta', 'deprecated', 'retired')),
  CONSTRAINT prices_context_window_check CHECK (context_window > 0)
);

CREATE TABLE gateway.price_tiers (
  vendor text NOT NULL DEFAULT '',
  model text NOT NULL,
  context_min_tokens int NOT NULL,
  input_usd_per_mtok numeric,
  output_usd_per_mtok numeric,
  cache_read_usd_per_mtok numeric,
  cache_write_usd_per_mtok numeric,
  PRIMARY KEY (vendor, model, context_min_tokens),
  FOREIGN KEY (vendor, model) REFERENCES gateway.prices (vendor, model),
  CONSTRAINT price_tiers_context_check CHECK (context_min_tokens > 0)
);

CREATE TABLE gateway.catalog_meta (
  id int PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  version text NOT NULL,
  as_of timestamptz NOT NULL DEFAULT now(),
  refreshed_at timestamptz,
  last_attempt_at timestamptz,
  last_error text NOT NULL DEFAULT '',
  stale_notified_at timestamptz,
  CONSTRAINT catalog_meta_version_check CHECK (version <> '')
);

CREATE TABLE gateway.ledger (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  at timestamptz NOT NULL DEFAULT now(),
  route text NOT NULL,
  link_position int NOT NULL,
  provider_account_id uuid,
  owner_team_id uuid,
  model text NOT NULL,
  plan_kind text NOT NULL,
  failure_class text NOT NULL,
  user_id uuid,
  agent_id uuid,
  run_id uuid,
  parent_run_id uuid,
  input_tokens int NOT NULL DEFAULT 0,
  output_tokens int NOT NULL DEFAULT 0,
  cache_read int NOT NULL DEFAULT 0,
  cache_write int NOT NULL DEFAULT 0,
  cache_write_1h int NOT NULL DEFAULT 0,
  reasoning int NOT NULL DEFAULT 0,
  usage_arrived boolean NOT NULL DEFAULT false,
  cost_micro_usd bigint,
  list_cost_micro_usd bigint,
  estimated boolean NOT NULL DEFAULT false,
  source text NOT NULL,
  source_id uuid,
  automation_id uuid,
  latency_ms int,
  charged_to_limit boolean NOT NULL DEFAULT false,
  price_source text,
  price_version text,
  service_tier text NOT NULL DEFAULT '',
  unknown_notified_at timestamptz,
  hold_id uuid,
  claim_token uuid,
  CONSTRAINT ledger_route_check CHECK (route <> ''),
  CONSTRAINT ledger_model_check CHECK (model <> ''),
  CONSTRAINT ledger_plan_check CHECK (plan_kind IN ('metered', 'subscription', 'local')),
  CONSTRAINT ledger_service_tier_check CHECK (service_tier IN ('', 'standard', 'flex', 'priority', 'batch', 'other')),
  CONSTRAINT ledger_position_check CHECK (link_position >= 0),
  CONSTRAINT ledger_tokens_nonneg CHECK (
    input_tokens >= 0 AND output_tokens >= 0 AND cache_read >= 0
    AND cache_write >= 0 AND cache_write_1h >= 0 AND cache_write_1h <= cache_write AND reasoning >= 0
  ),
  CONSTRAINT ledger_cost_nonneg CHECK (cost_micro_usd IS NULL OR cost_micro_usd >= 0),
  CONSTRAINT ledger_list_cost_nonneg CHECK (list_cost_micro_usd IS NULL OR list_cost_micro_usd >= 0),
  CONSTRAINT ledger_list_cost_plan_check CHECK (plan_kind <> 'metered' OR list_cost_micro_usd IS NULL),
  CONSTRAINT ledger_source_check CHECK (source IN ('chat', 'task', 'automation', 'knowledge', 'memory', 'system')),
  CONSTRAINT ledger_payer_check CHECK (user_id IS NOT NULL OR source = 'system'),
  CONSTRAINT ledger_latency_check CHECK (latency_ms IS NULL OR latency_ms >= 0),
  CONSTRAINT ledger_cost_plan_check CHECK (
    (plan_kind = 'metered' AND price_source IS NOT NULL AND (cost_micro_usd IS NOT NULL OR price_source = 'unknown'))
    OR (plan_kind IN ('subscription', 'local') AND cost_micro_usd IS NULL AND price_source IS NULL)
  ),
  CONSTRAINT ledger_price_source_check CHECK (
    (cost_micro_usd IS NULL AND (price_source IS NULL OR price_source = 'unknown'))
    OR (cost_micro_usd IS NOT NULL AND price_source IN ('override', 'provider', 'provider_list', 'models_dev', 'estimate', 'not_billed'))
  ),
  CONSTRAINT ledger_estimate_check CHECK (
    (estimated AND cost_micro_usd IS NOT NULL AND price_source = 'estimate')
    OR (NOT estimated AND COALESCE(price_source, '') <> 'estimate')
  ),
  CONSTRAINT ledger_automation_check CHECK (
    source <> 'automation' OR automation_id IS NOT NULL
  ),
  CONSTRAINT ledger_charged_to_limit_check CHECK (
    NOT charged_to_limit OR plan_kind = 'metered'
  ),
  CONSTRAINT ledger_unknown_notified_check CHECK (
    unknown_notified_at IS NULL OR price_source = 'unknown'
  ),
  CONSTRAINT ledger_claim_token_check CHECK (
    claim_token IS NULL OR (source = 'task' AND source_id IS NOT NULL)
  )
);

CREATE INDEX ledger_run ON gateway.ledger (run_id);
CREATE INDEX ledger_parent ON gateway.ledger (parent_run_id);
CREATE INDEX ledger_at ON gateway.ledger (at);
CREATE INDEX ledger_user_at ON gateway.ledger (user_id, at);
CREATE UNIQUE INDEX ledger_unknown_notified_pair
  ON gateway.ledger (provider_account_id, model)
  WHERE unknown_notified_at IS NOT NULL;
CREATE UNIQUE INDEX ledger_hold_id
  ON gateway.ledger (hold_id)
  WHERE hold_id IS NOT NULL;
CREATE INDEX ledger_task_claim
  ON gateway.ledger (source_id, claim_token)
  WHERE claim_token IS NOT NULL;

-- usage_daily stores totals at day, payer, workspace, agent, provider account,
-- model, plan and source grain. user_id is null for system rows, as in ledger.
CREATE TABLE gateway.usage_daily (
  day date NOT NULL,
  user_id uuid,
  owner_team_id uuid,
  agent_id uuid,
  provider_account_id uuid,
  model text NOT NULL,
  plan_kind text NOT NULL,
  source text NOT NULL,
  calls bigint NOT NULL DEFAULT 0,
  errors bigint NOT NULL DEFAULT 0,
  input_tokens bigint NOT NULL DEFAULT 0,
  output_tokens bigint NOT NULL DEFAULT 0,
  cache_read bigint NOT NULL DEFAULT 0,
  cache_write bigint NOT NULL DEFAULT 0,
  cache_write_1h bigint NOT NULL DEFAULT 0,
  reasoning bigint NOT NULL DEFAULT 0,
  unpriced_calls bigint NOT NULL DEFAULT 0,
  estimated boolean NOT NULL DEFAULT false,
  cost_micro_usd bigint,
  list_cost_micro_usd bigint,
  CONSTRAINT usage_daily_model_check CHECK (model <> ''),
  CONSTRAINT usage_daily_plan_kind_check CHECK (plan_kind IN ('metered', 'subscription', 'local')),
  CONSTRAINT usage_daily_source_check CHECK (source IN ('chat', 'task', 'automation', 'knowledge', 'memory', 'system')),
  CONSTRAINT usage_daily_payer_check CHECK (user_id IS NOT NULL OR source = 'system'),
  CONSTRAINT usage_daily_counts_check CHECK (
    calls >= 0 AND errors >= 0 AND errors <= calls AND input_tokens >= 0 AND output_tokens >= 0
    AND cache_read >= 0 AND cache_write >= 0 AND cache_write_1h >= 0
    AND cache_write_1h <= cache_write AND reasoning >= 0 AND unpriced_calls >= 0
    AND unpriced_calls <= calls
  ),
  CONSTRAINT usage_daily_money_check CHECK (
    (cost_micro_usd IS NULL OR cost_micro_usd >= 0)
    AND (list_cost_micro_usd IS NULL OR list_cost_micro_usd >= 0)
    AND (plan_kind = 'metered' OR cost_micro_usd IS NULL)
    AND (plan_kind <> 'metered' OR list_cost_micro_usd IS NULL)
  ),
  CONSTRAINT usage_daily_key UNIQUE NULLS NOT DISTINCT
    (day, user_id, owner_team_id, agent_id, provider_account_id, model, plan_kind, source)
);

CREATE INDEX usage_daily_user_day ON gateway.usage_daily (user_id, day);

-- Records which closed days usage_daily covers and in which time zone.
CREATE TABLE gateway.usage_daily_state (
  id boolean PRIMARY KEY DEFAULT true CHECK (id),
  rolled_through date NOT NULL,
  time_zone text NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE gateway.usage_limits (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  kind text NOT NULL,
  subject_id uuid,
  amount_micro_usd bigint NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT usage_limits_kind_check CHECK (kind IN ('workspace', 'person_default', 'person', 'automation', 'ceiling')),
  CONSTRAINT usage_limits_subject_check CHECK (
    (kind IN ('workspace', 'person_default', 'ceiling') AND subject_id IS NULL)
    OR (kind IN ('person', 'automation') AND subject_id IS NOT NULL)
  ),
  CONSTRAINT usage_limits_amount_check CHECK (amount_micro_usd >= 0),
  CONSTRAINT usage_limits_key UNIQUE NULLS NOT DISTINCT (kind, subject_id)
);

CREATE TABLE gateway.usage_spend (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  kind text NOT NULL,
  subject_id uuid,
  period_start date NOT NULL,
  spent_micro_usd bigint NOT NULL DEFAULT 0,
  held_micro_usd bigint NOT NULL DEFAULT 0,
  -- The limit amount in force at the last refused call of the period.
  refused_limit_micro_usd bigint,
  CONSTRAINT usage_spend_kind_check CHECK (kind IN ('workspace', 'person', 'automation')),
  CONSTRAINT usage_spend_subject_check CHECK (
    (kind = 'workspace' AND subject_id IS NULL)
    OR (kind IN ('person', 'automation') AND subject_id IS NOT NULL)
  ),
  CONSTRAINT usage_spend_spent_check CHECK (spent_micro_usd >= 0),
  CONSTRAINT usage_spend_held_check CHECK (held_micro_usd >= 0),
  CONSTRAINT usage_spend_refused_check CHECK (refused_limit_micro_usd >= 0),
  CONSTRAINT usage_spend_key UNIQUE NULLS NOT DISTINCT (kind, subject_id, period_start)
);

-- One row per spend limit notice sent: a threshold of one limit amount for one
-- subject and period is noticed once.
CREATE TABLE gateway.usage_notices (
  kind text NOT NULL,
  subject_id uuid,
  period_start date NOT NULL,
  threshold smallint NOT NULL,
  limit_micro_usd bigint NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT usage_notices_kind_check CHECK (kind IN ('workspace', 'person')),
  CONSTRAINT usage_notices_subject_check CHECK (
    (kind = 'workspace' AND subject_id IS NULL)
    OR (kind = 'person' AND subject_id IS NOT NULL)
  ),
  CONSTRAINT usage_notices_threshold_check CHECK (threshold IN (80, 100)),
  CONSTRAINT usage_notices_limit_check CHECK (limit_micro_usd >= 0),
  CONSTRAINT usage_notices_key UNIQUE NULLS NOT DISTINCT (kind, subject_id, period_start, threshold, limit_micro_usd)
);

CREATE TABLE gateway.usage_holds (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  period_start date NOT NULL,
  amount_micro_usd bigint NOT NULL CHECK (amount_micro_usd > 0),
  user_id uuid,
  source text NOT NULL DEFAULT '',
  automation_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  CHECK (source <> 'automation' OR automation_id IS NOT NULL)
);

CREATE INDEX usage_holds_created_at_idx ON gateway.usage_holds (created_at);

-- True for the role that owns the gateway tables.
-- +goose StatementBegin
CREATE FUNCTION gateway.serving()
RETURNS boolean
LANGUAGE sql
STABLE
PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $$
  SELECT current_user = (
    SELECT pg_get_userbyid(c.relowner)
    FROM pg_class AS c
    WHERE c.oid = 'gateway.provider_accounts'::regclass
  );
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gateway.set_provider_pricing_map(account_id uuid, pricing_vendor text, models jsonb)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
  IF NOT ('settings:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))) THEN
    RAISE EXCEPTION 'pricing map requires settings:manage' USING ERRCODE = '42501';
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
      AND (a.house OR identity.may_manage_provider(a.owner_user_id, a.visibility))
  ) THEN
    RAISE EXCEPTION 'pricing map requires account access' USING ERRCODE = '42501';
  END IF;
  IF jsonb_typeof(models) <> 'object' THEN
    RAISE EXCEPTION 'pricing models must be an object' USING ERRCODE = '22023';
  END IF;
  IF jsonb_path_exists(models, 'strict $.* ? (@.type() != "string")') THEN
    RAISE EXCEPTION 'pricing model values must be strings' USING ERRCODE = '22023';
  END IF;
  IF jsonb_array_length(jsonb_path_query_array(models, '$.*')) > 2000 THEN
    RAISE EXCEPTION 'pricing map exceeds its entry limit' USING ERRCODE = '23514', CONSTRAINT = 'provider_accounts_pricing_models_check';
  END IF;
  UPDATE gateway.provider_accounts
  SET pricing_provider = pricing_vendor, pricing_models = models
  WHERE id = account_id;
  RETURN FOUND;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.set_provider_pricing_map(uuid, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.set_provider_pricing_map(uuid, text, jsonb) TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION gateway.shared_route_name_taken(route_name text, exclude_id uuid DEFAULT NULL)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
  SELECT EXISTS (
    SELECT 1 FROM gateway.routes
    WHERE name = route_name
      AND (installed OR visibility <> 'private')
      AND (exclude_id IS NULL OR id <> exclude_id)
  );
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.shared_route_name_taken(text, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.shared_route_name_taken(text, uuid) TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION gateway.provider_account_used_by_shared_route(account_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
  SELECT EXISTS (
    SELECT 1
    FROM gateway.route_links AS l
    JOIN gateway.routes AS r ON r.id = l.route_id
    WHERE l.provider_account_id = account_id
      AND (r.installed OR r.visibility <> 'private')
  );
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.provider_account_used_by_shared_route(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.provider_account_used_by_shared_route(uuid) TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION gateway.route_has_private_account(target_route_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
  SELECT EXISTS (
    SELECT 1
    FROM gateway.route_links AS l
    JOIN gateway.provider_accounts AS a ON a.id = l.provider_account_id
    WHERE l.route_id = target_route_id
      AND a.visibility = 'private'
  );
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.route_has_private_account(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.route_has_private_account(uuid) TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION gateway.usage_limit_set(p_kind text, p_subject uuid, p_amount bigint)
RETURNS bigint
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
  v_old_amount bigint;
  v_found boolean;
BEGIN
  IF NULLIF(pg_catalog.current_setting('upmo.user_id', true), '')::uuid IS NULL THEN
    RAISE EXCEPTION 'gateway: user_id is required' USING ERRCODE = '42501';
  END IF;

  IF NOT COALESCE(
    'settings:manage' = ANY (pg_catalog.string_to_array(NULLIF(pg_catalog.current_setting('upmo.allow', true), ''), ',')),
    false
  ) THEN
    RAISE EXCEPTION 'gateway: changing spend limits needs settings:manage' USING ERRCODE = '42501';
  END IF;

  IF p_kind IS NULL OR p_kind NOT IN ('workspace', 'person_default', 'person', 'automation') THEN
    RAISE EXCEPTION 'gateway: limit kind % is not allowed', COALESCE(p_kind, '<null>') USING ERRCODE = '42501';
  END IF;

  IF p_kind IN ('workspace', 'person_default') AND p_subject IS NOT NULL THEN
    RAISE EXCEPTION 'gateway: limit kind % must not have a subject_id', p_kind USING ERRCODE = '42501';
  END IF;

  IF p_kind IN ('person', 'automation') AND p_subject IS NULL THEN
    RAISE EXCEPTION 'gateway: limit kind % requires a subject_id', p_kind USING ERRCODE = '42501';
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(
    pg_catalog.hashtext('gateway.usage_limits:' || p_kind || ':' || COALESCE(p_subject::text, ''))
  );

  SELECT amount_micro_usd
  INTO v_old_amount
  FROM gateway.usage_limits
  WHERE kind = p_kind
    AND subject_id IS NOT DISTINCT FROM p_subject
  FOR UPDATE;

  v_found := FOUND;

  IF NOT v_found AND p_amount IS NULL THEN
    RETURN NULL;
  END IF;

  IF v_found AND v_old_amount = p_amount THEN
    RETURN v_old_amount;
  END IF;

  IF p_amount IS NULL THEN
    DELETE FROM gateway.usage_limits
    WHERE kind = p_kind
      AND subject_id IS NOT DISTINCT FROM p_subject;
  ELSIF NOT v_found THEN
    INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd)
    VALUES (p_kind, p_subject, p_amount);
  ELSE
    UPDATE gateway.usage_limits
    SET amount_micro_usd = p_amount,
        updated_at = pg_catalog.now()
    WHERE kind = p_kind
      AND subject_id IS NOT DISTINCT FROM p_subject;
  END IF;

  RETURN v_old_amount;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.usage_limit_set(text, uuid, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.usage_limit_set(text, uuid, bigint) TO upmo_app;

ALTER TABLE gateway.provider_accounts ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.provider_accounts FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.provider_models ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.provider_models FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.credentials FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.account_models_seen ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.account_models_seen FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.price_overrides ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.price_overrides FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.routes ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.routes FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.route_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.route_links FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.ledger ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.ledger FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_limits ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_limits FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_spend ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_spend FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_holds ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_holds FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_notices ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_notices FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_daily ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_daily FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_daily_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.usage_daily_state FORCE ROW LEVEL SECURITY;

CREATE POLICY provider_accounts_service ON gateway.provider_accounts
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY provider_accounts_select ON gateway.provider_accounts
  FOR SELECT
  USING (
    identity.may_use(owner_user_id, visibility, team_ids)
    OR identity.may_manage(owner_user_id, visibility)
  );

CREATE POLICY provider_accounts_insert ON gateway.provider_accounts
  FOR INSERT
  WITH CHECK (
    NOT house
    AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND identity.may_manage_provider(owner_user_id, visibility)
  );

CREATE POLICY provider_accounts_update ON gateway.provider_accounts
  FOR UPDATE
  USING (NOT house AND identity.may_manage_provider(owner_user_id, visibility))
  WITH CHECK (NOT house AND identity.may_manage_provider(owner_user_id, visibility));

CREATE POLICY provider_accounts_delete ON gateway.provider_accounts
  FOR DELETE
  USING (NOT house AND identity.may_manage_provider(owner_user_id, visibility));

CREATE POLICY provider_models_service ON gateway.provider_models
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY provider_models_select ON gateway.provider_models
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
  ));

CREATE POLICY provider_models_insert ON gateway.provider_models
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
      AND identity.may_manage_provider(a.owner_user_id, a.visibility)
  ));

CREATE POLICY provider_models_delete ON gateway.provider_models
  FOR DELETE
  USING (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
      AND identity.may_manage_provider(a.owner_user_id, a.visibility)
  ));

CREATE POLICY credentials_service ON gateway.credentials
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY credentials_manage ON gateway.credentials
  FOR ALL
  USING (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.credential_ref = ref
      AND NOT a.house
      AND identity.may_manage_provider(a.owner_user_id, a.visibility)
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.credential_ref = ref
      AND NOT a.house
      AND identity.may_manage_provider(a.owner_user_id, a.visibility)
  ));

CREATE POLICY account_models_seen_service ON gateway.account_models_seen
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY account_models_seen_select ON gateway.account_models_seen
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
  ));

CREATE POLICY account_models_seen_insert ON gateway.account_models_seen
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
      AND identity.may_manage_provider(a.owner_user_id, a.visibility)
  ));

CREATE POLICY account_models_seen_delete ON gateway.account_models_seen
  FOR DELETE
  USING (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
      AND identity.may_manage_provider(a.owner_user_id, a.visibility)
  ));

CREATE POLICY price_overrides_service ON gateway.price_overrides
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY price_overrides_select ON gateway.price_overrides
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM gateway.provider_accounts AS a
    WHERE a.id = account_id
  ));

CREATE POLICY price_overrides_write ON gateway.price_overrides
  FOR ALL
  USING (
    'settings:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND EXISTS (
      SELECT 1 FROM gateway.provider_accounts AS a
      WHERE a.id = account_id
    )
  )
  WITH CHECK (
    'settings:manage' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    AND EXISTS (
      SELECT 1 FROM gateway.provider_accounts AS a
      WHERE a.id = account_id
    )
  );

CREATE POLICY routes_service ON gateway.routes
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY routes_select ON gateway.routes
  FOR SELECT
  USING (
    installed
    OR identity.may_use(owner_user_id, visibility, team_ids)
    OR identity.may_manage(owner_user_id, visibility)
  );

CREATE POLICY routes_insert ON gateway.routes
  FOR INSERT
  WITH CHECK (
    NOT installed
    AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
    AND identity.may_manage_route(owner_user_id, visibility)
  );

CREATE POLICY routes_update ON gateway.routes
  FOR UPDATE
  USING (NOT installed AND identity.may_manage_route(owner_user_id, visibility))
  WITH CHECK (NOT installed AND identity.may_manage_route(owner_user_id, visibility));

CREATE POLICY routes_delete ON gateway.routes
  FOR DELETE
  USING (NOT installed AND identity.may_manage_route(owner_user_id, visibility));

CREATE POLICY route_links_service ON gateway.route_links
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY route_links_select ON gateway.route_links
  FOR SELECT
  USING (EXISTS (
    SELECT 1 FROM gateway.routes AS r
    WHERE r.id = route_id
  ));

CREATE POLICY route_links_insert ON gateway.route_links
  FOR INSERT
  WITH CHECK (EXISTS (
    SELECT 1 FROM gateway.routes AS r
    WHERE r.id = route_id
      AND NOT r.installed
      AND identity.may_manage_route(r.owner_user_id, r.visibility)
  ));

CREATE POLICY route_links_update ON gateway.route_links
  FOR UPDATE
  USING (EXISTS (
    SELECT 1 FROM gateway.routes AS r
    WHERE r.id = route_id
      AND NOT r.installed
      AND identity.may_manage_route(r.owner_user_id, r.visibility)
  ))
  WITH CHECK (EXISTS (
    SELECT 1 FROM gateway.routes AS r
    WHERE r.id = route_id
      AND NOT r.installed
      AND identity.may_manage_route(r.owner_user_id, r.visibility)
  ));

CREATE POLICY route_links_delete ON gateway.route_links
  FOR DELETE
  USING (EXISTS (
    SELECT 1 FROM gateway.routes AS r
    WHERE r.id = route_id
      AND NOT r.installed
      AND identity.may_manage_route(r.owner_user_id, r.visibility)
  ));

CREATE POLICY ledger_service ON gateway.ledger
  FOR ALL
  USING ((SELECT gateway.serving()))
  WITH CHECK ((SELECT gateway.serving()));

CREATE POLICY ledger_select ON gateway.ledger
  FOR SELECT TO upmo_app
  USING (
    user_id = (SELECT NULLIF(current_setting('upmo.user_id', true), '')::uuid)
    OR (SELECT 'usage:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
  );

CREATE POLICY usage_limits_service ON gateway.usage_limits
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY usage_limits_select ON gateway.usage_limits
  FOR SELECT TO upmo_app
  USING (
    NULLIF(current_setting('upmo.user_id', true), '')::uuid IS NOT NULL
    AND (
      kind IN ('workspace', 'person_default', 'ceiling')
      OR (kind = 'person' AND subject_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
      OR 'usage:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    )
  );

CREATE POLICY usage_spend_service ON gateway.usage_spend
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY usage_spend_select ON gateway.usage_spend
  FOR SELECT TO upmo_app
  USING (
    NULLIF(current_setting('upmo.user_id', true), '')::uuid IS NOT NULL
    AND (
      (kind = 'person' AND subject_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid)
      OR 'usage:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ','))
    )
  );

CREATE POLICY usage_holds_service ON gateway.usage_holds
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY usage_notices_service ON gateway.usage_notices
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY usage_daily_service ON gateway.usage_daily
  FOR ALL
  USING ((SELECT gateway.serving()))
  WITH CHECK ((SELECT gateway.serving()));

CREATE POLICY usage_daily_select ON gateway.usage_daily
  FOR SELECT TO upmo_app
  USING (
    user_id = (SELECT NULLIF(current_setting('upmo.user_id', true), '')::uuid)
    OR (SELECT 'usage:view' = ANY (string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')))
  );

CREATE POLICY usage_daily_state_service ON gateway.usage_daily_state
  FOR ALL
  USING ((SELECT gateway.serving()))
  WITH CHECK ((SELECT gateway.serving()));

CREATE POLICY usage_daily_state_select ON gateway.usage_daily_state
  FOR SELECT TO upmo_app
  USING ((SELECT NULLIF(current_setting('upmo.user_id', true), '')) IS NOT NULL);

GRANT USAGE ON SCHEMA gateway TO upmo_app;
GRANT SELECT, INSERT, DELETE ON gateway.provider_accounts TO upmo_app;
GRANT UPDATE (
  name, plan_kind, base_url, status, checked_at, status_started_at, enabled,
  key_hint, key_changed_at, key_changed_by, updated_at, visibility, team_ids
) ON gateway.provider_accounts TO upmo_app;
GRANT SELECT, INSERT, DELETE ON gateway.provider_models TO upmo_app;
-- Brain writes the keys people save and never reads one back: it sees a
-- credential's ref, key id and age, not its ciphertext or its wrap.
GRANT SELECT (ref, key_id, created_at) ON gateway.credentials TO upmo_app;
GRANT INSERT (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce, created_at) ON gateway.credentials TO upmo_app;
GRANT UPDATE (ciphertext, nonce, key_id, wrapped_key, wrap_nonce, created_at) ON gateway.credentials TO upmo_app;
GRANT DELETE ON gateway.credentials TO upmo_app;
GRANT SELECT, INSERT, DELETE ON gateway.account_models_seen TO upmo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON gateway.price_overrides TO upmo_app;
GRANT SELECT, INSERT, DELETE ON gateway.routes TO upmo_app;
GRANT UPDATE (name, capability, decision, visibility, team_ids, updated_at) ON gateway.routes TO upmo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON gateway.route_links TO upmo_app;
GRANT SELECT ON gateway.prices, gateway.price_tiers TO upmo_app;
GRANT SELECT ON gateway.ledger TO upmo_app;
GRANT SELECT (kind, subject_id, amount_micro_usd, updated_at) ON gateway.usage_limits TO upmo_app;
GRANT SELECT (kind, subject_id, period_start, spent_micro_usd, held_micro_usd) ON gateway.usage_spend TO upmo_app;
GRANT SELECT ON gateway.usage_daily TO upmo_app;
GRANT SELECT ON gateway.usage_daily_state TO upmo_app;

-- The bundle tables had no row security. Only the owner and the gateway
-- process read them.
ALTER TABLE gateway.tool_bundles ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.tool_bundles FORCE ROW LEVEL SECURITY;
ALTER TABLE gateway.tool_bundle_tools ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.tool_bundle_tools FORCE ROW LEVEL SECURITY;

CREATE POLICY tool_bundles_service ON gateway.tool_bundles
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

CREATE POLICY tool_bundle_tools_service ON gateway.tool_bundle_tools
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

-- True only for the role cmd/gateway logs in as. That role is not the table
-- owner, so gateway.serving() stays false for it.
-- +goose StatementBegin
CREATE FUNCTION gateway.dispatching()
RETURNS boolean
LANGUAGE sql
STABLE
PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $$
  SELECT current_user = 'upmo_gateway';
$$;
-- +goose StatementEnd

-- The gateway process dispatches as upmo_gateway: it reads routes and
-- prices, and writes the ledger, spend and holds. The
-- column lists limit what it reads and writes; each policy lets the granted
-- command see every row, because a dispatch has no person's settings.
GRANT USAGE ON SCHEMA gateway TO upmo_gateway;
GRANT SELECT ON gateway.provider_accounts TO upmo_gateway;
GRANT UPDATE (status, checked_at, status_started_at) ON gateway.provider_accounts TO upmo_gateway;
GRANT SELECT ON gateway.provider_models TO upmo_gateway;
GRANT SELECT ON gateway.routes, gateway.route_links, gateway.prices, gateway.price_tiers TO upmo_gateway;
GRANT SELECT ON gateway.tool_bundles, gateway.tool_bundle_tools TO upmo_gateway;
-- The call pricing reads the account's override and its discovered list
-- price. On the ledger, gateway reads only what Settle (hold_id) and the
-- unpriced-model notice (the rest) filter on; it never reads a call's
-- people, tokens or cost back.
GRANT SELECT ON gateway.price_overrides, gateway.account_models_seen TO upmo_gateway;
GRANT SELECT (id, at, hold_id, provider_account_id, model, price_source, service_tier, unknown_notified_at) ON gateway.ledger TO upmo_gateway;
GRANT INSERT ON gateway.ledger TO upmo_gateway;
GRANT UPDATE (unknown_notified_at) ON gateway.ledger TO upmo_gateway;
GRANT SELECT ON gateway.usage_limits TO upmo_gateway;
GRANT SELECT, INSERT, UPDATE ON gateway.usage_spend TO upmo_gateway;
GRANT SELECT, INSERT, DELETE ON gateway.usage_holds TO upmo_gateway;
GRANT EXECUTE ON FUNCTION gateway.serving() TO upmo_gateway;

CREATE POLICY provider_accounts_dispatch ON gateway.provider_accounts FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY provider_accounts_dispatch_status ON gateway.provider_accounts FOR UPDATE TO upmo_gateway USING (true) WITH CHECK (true);
CREATE POLICY provider_models_dispatch ON gateway.provider_models FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY routes_dispatch ON gateway.routes FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY route_links_dispatch ON gateway.route_links FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY tool_bundles_dispatch ON gateway.tool_bundles FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY tool_bundle_tools_dispatch ON gateway.tool_bundle_tools FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY price_overrides_dispatch ON gateway.price_overrides FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY account_models_seen_dispatch ON gateway.account_models_seen FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY ledger_dispatch_select ON gateway.ledger FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY ledger_dispatch_insert ON gateway.ledger FOR INSERT TO upmo_gateway WITH CHECK (true);
CREATE POLICY ledger_dispatch_notice ON gateway.ledger FOR UPDATE TO upmo_gateway USING (true) WITH CHECK (true);
CREATE POLICY usage_limits_dispatch ON gateway.usage_limits FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY usage_spend_dispatch_select ON gateway.usage_spend FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY usage_spend_dispatch_insert ON gateway.usage_spend FOR INSERT TO upmo_gateway WITH CHECK (true);
CREATE POLICY usage_spend_dispatch_update ON gateway.usage_spend FOR UPDATE TO upmo_gateway USING (true) WITH CHECK (true);
CREATE POLICY usage_holds_dispatch_select ON gateway.usage_holds FOR SELECT TO upmo_gateway USING (true);
CREATE POLICY usage_holds_dispatch_insert ON gateway.usage_holds FOR INSERT TO upmo_gateway WITH CHECK (true);
CREATE POLICY usage_holds_dispatch_delete ON gateway.usage_holds FOR DELETE TO upmo_gateway USING (true);

-- The person policies on these tables apply to every role, so the gateway
-- role runs their checks too. They read only upmo_ settings, which the
-- gateway never sets, so they admit nothing on their own.
GRANT EXECUTE ON FUNCTION identity.can_use(uuid, uuid[], uuid, text, uuid[]) TO upmo_gateway;
GRANT EXECUTE ON FUNCTION identity.may_use(uuid, text, uuid[]) TO upmo_gateway;
GRANT EXECUTE ON FUNCTION identity.may_manage(uuid, text) TO upmo_gateway;
GRANT EXECUTE ON FUNCTION identity.may_manage_provider(uuid, text) TO upmo_gateway;
GRANT EXECUTE ON FUNCTION identity.member_providers_allowed() TO upmo_gateway;
GRANT EXECUTE ON FUNCTION identity.may_manage_route(uuid, text) TO upmo_gateway;
GRANT EXECUTE ON FUNCTION identity.member_routes_allowed() TO upmo_gateway;

-- The schema heads /version reports, for roles that may not read the goose
-- tables.
-- +goose StatementBegin
CREATE FUNCTION gateway.schema_versions()
RETURNS TABLE (schema_name text, version bigint)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  s text;
  v bigint;
BEGIN
  FOR s IN
    SELECT n.nspname::text
    FROM pg_class AS c
    JOIN pg_namespace AS n ON n.oid = c.relnamespace
    WHERE c.relname = 'goose_db_version'
      AND c.relkind = 'r'
      AND n.nspname = ANY (ARRAY['audit', 'identity', 'memory', 'knowledge', 'tasks', 'chat',
        'decisions', 'artifacts', 'runtime', 'gateway', 'notices', 'agents', 'platform'])
    ORDER BY 1
  LOOP
    EXECUTE format('SELECT COALESCE(max(version_id), 0) FROM %I.goose_db_version WHERE is_applied AND version_id > 0', s) INTO v;
    schema_name := s;
    version := v;
    RETURN NEXT;
  END LOOP;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.schema_versions() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.schema_versions() TO upmo_gateway, upmo_app;

-- sandbox_credential_refs binds a sandbox to the credential refs its task may
-- use. UPM-406 writes it through a definer of its own. No serving role has a
-- privilege on it.
CREATE TABLE gateway.sandbox_credential_refs (
  sandbox_id text NOT NULL,
  ref text NOT NULL,
  PRIMARY KEY (sandbox_id, ref),
  CONSTRAINT sandbox_credential_refs_sandbox_check CHECK (sandbox_id ~ '^[A-Za-z0-9._-]{1,64}$'),
  CONSTRAINT sandbox_credential_refs_ref_check CHECK (ref ~ '^[A-Za-z0-9_]{1,64}$')
);

ALTER TABLE gateway.sandbox_credential_refs ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.sandbox_credential_refs FORCE ROW LEVEL SECURITY;

CREATE POLICY sandbox_credential_refs_service ON gateway.sandbox_credential_refs
  FOR ALL
  USING (gateway.serving())
  WITH CHECK (gateway.serving());

-- Sandboxd calls this once at Create, as upmo_sandbox, to bind the sandbox to
-- the task's pending row. Brain chose the proxy secret and stored its hash
-- with the row, so the call must present that same hash and sandbox_id must
-- still be null. It sets sandbox_id only; anything else is 42501 and writes
-- nothing.
-- +goose StatementBegin
CREATE FUNCTION gateway.attach_sandbox_credential(task uuid, sandbox text, secret_hash bytea)
RETURNS void
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  n bigint;
BEGIN
  IF task IS NULL OR sandbox IS NULL OR sandbox !~ '^[A-Za-z0-9._-]{1,64}$'
     OR secret_hash IS NULL OR octet_length(secret_hash) <> 32 THEN
    RAISE EXCEPTION 'gateway: sandbox credential refused' USING ERRCODE = '42501';
  END IF;
  UPDATE runtime.task_sandboxes AS t
  SET sandbox_id = sandbox
  WHERE t.task_id = task
    AND t.sandbox_id IS NULL
    AND t.proxy_secret_hash = secret_hash;
  GET DIAGNOSTICS n = ROW_COUNT;
  IF n <> 1 THEN
    RAISE EXCEPTION 'gateway: sandbox credential refused' USING ERRCODE = '42501';
  END IF;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.attach_sandbox_credential(uuid, text, bytea) FROM PUBLIC;
GRANT USAGE ON SCHEMA gateway TO upmo_sandbox;
GRANT EXECUTE ON FUNCTION gateway.attach_sandbox_credential(uuid, text, bytea) TO upmo_sandbox;

-- Bind one existing credential ref to a live sandbox after its task row has
-- been attached with the same proxy-secret hash.
-- +goose StatementBegin
CREATE FUNCTION gateway.bind_sandbox_credential(sandbox_id text, ref text, secret_hash bytea)
RETURNS void
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  n bigint;
BEGIN
  IF session_user <> 'upmo_sandbox'
     OR sandbox_id IS NULL OR sandbox_id !~ '^[A-Za-z0-9._-]{1,64}$'
     OR ref IS NULL OR ref !~ '^[A-Za-z0-9_]{1,64}$'
     OR secret_hash IS NULL OR octet_length(secret_hash) <> 32
     OR NOT EXISTS (
       SELECT 1
       FROM runtime.task_sandboxes AS box
       JOIN tasks.tasks AS task ON task.id = box.task_id
       WHERE box.sandbox_id = bind_sandbox_credential.sandbox_id
         AND box.proxy_secret_hash = bind_sandbox_credential.secret_hash
         AND box.expires_at > clock_timestamp()
         AND NOT task.paused
         AND task.status IN ('Preparing', 'Planning', 'Working', 'Verifying')
     )
     OR NOT EXISTS (
       SELECT 1 FROM gateway.credentials AS c
       WHERE c.ref = bind_sandbox_credential.ref
     ) THEN
    RAISE EXCEPTION 'gateway: sandbox credential refused' USING ERRCODE = '42501';
  END IF;
  INSERT INTO gateway.sandbox_credential_refs (sandbox_id, ref)
  VALUES (bind_sandbox_credential.sandbox_id, bind_sandbox_credential.ref)
  ON CONFLICT DO NOTHING;
  GET DIAGNOSTICS n = ROW_COUNT;
  IF n <> 1 THEN
    RAISE EXCEPTION 'gateway: sandbox credential refused' USING ERRCODE = '42501';
  END IF;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.bind_sandbox_credential(text, text, bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.bind_sandbox_credential(text, text, bytea) TO upmo_sandbox;

-- True only when the hash matches the sandbox's stored proxy secret hash, the
-- ref is bound to that sandbox and stored, and the sandbox's task is live. It
-- never reads upmo.user_id. Only the owner calls it.
-- +goose StatementBegin
CREATE FUNCTION gateway.sandbox_may_open(sandbox_id text, ref text, secret_hash bytea)
RETURNS boolean
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
  IF sandbox_id IS NULL OR sandbox_id !~ '^[A-Za-z0-9._-]{1,64}$'
     OR ref IS NULL OR ref !~ '^[A-Za-z0-9_]{1,64}$'
     OR secret_hash IS NULL OR octet_length(secret_hash) <> 32 THEN
    RETURN false;
  END IF;
  RETURN EXISTS (
    SELECT 1
    FROM runtime.task_sandboxes AS box
    JOIN tasks.tasks AS task ON task.id = box.task_id
    WHERE box.sandbox_id = sandbox_may_open.sandbox_id
      AND box.proxy_secret_hash = sandbox_may_open.secret_hash
      AND box.expires_at > clock_timestamp()
      AND NOT task.paused
      AND task.status IN ('Preparing', 'Planning', 'Working', 'Verifying')
  ) AND EXISTS (
    SELECT 1 FROM gateway.sandbox_credential_refs AS bound
    WHERE bound.sandbox_id = sandbox_may_open.sandbox_id
      AND bound.ref = sandbox_may_open.ref
  ) AND EXISTS (
    SELECT 1 FROM gateway.credentials AS c WHERE c.ref = sandbox_may_open.ref
  );
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.sandbox_may_open(text, text, bytea) FROM PUBLIC;

-- The one credential read sandboxd has: the sealed row of one bound ref, only
-- as upmo_sandbox and only while sandbox_may_open holds. Every refusal is the
-- same 42501.
-- Inside a definer current_user is the owner, so the caller is checked by
-- its login: sandboxd logs in as upmo_sandbox.
-- +goose StatementBegin
CREATE FUNCTION gateway.credential_for_sandbox(sandbox_id text, ref text, secret_hash bytea)
RETURNS TABLE (ciphertext bytea, nonce bytea, key_id text)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
  IF session_user <> 'upmo_sandbox'
     OR NOT gateway.sandbox_may_open(credential_for_sandbox.sandbox_id, credential_for_sandbox.ref, credential_for_sandbox.secret_hash) THEN
    RAISE EXCEPTION 'gateway: sandbox credential refused' USING ERRCODE = '42501';
  END IF;
  RETURN QUERY
    SELECT c.ciphertext, c.nonce, c.key_id
    FROM gateway.credentials AS c
    WHERE c.ref = credential_for_sandbox.ref;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.credential_for_sandbox(text, text, bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.credential_for_sandbox(text, text, bytea) TO upmo_sandbox;

-- Per-claim model spend of the caller's own tasks, the runner's only read of
-- the ledger. Unpriced rows count as 0. Only a upmo_runner login may call it.
-- +goose StatementBegin
CREATE FUNCTION gateway.task_ledger_totals(p_task_id uuid DEFAULT NULL, p_claim_token uuid DEFAULT NULL)
RETURNS TABLE (task_id uuid, claim_token uuid, total_micro_usd bigint)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  v_owner uuid := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
BEGIN
  IF session_user <> 'upmo_runner' THEN
    RAISE EXCEPTION 'gateway: task ledger refused' USING ERRCODE = '42501';
  END IF;
  IF v_owner IS NULL THEN
    RETURN;
  END IF;
  RETURN QUERY
    SELECT l.source_id, l.claim_token,
           COALESCE(LEAST(SUM(COALESCE(l.cost_micro_usd, 0)), 9223372036854775807), 0)::bigint
    FROM gateway.ledger AS l
    JOIN tasks.tasks AS task ON task.id = l.source_id
    WHERE l.source = 'task'
      AND l.source_id IS NOT NULL
      AND l.claim_token IS NOT NULL
      AND task.owner_user_id = v_owner
      AND (p_task_id IS NULL OR l.source_id = p_task_id)
      AND (p_claim_token IS NULL OR l.claim_token = p_claim_token)
    GROUP BY l.source_id, l.claim_token;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.task_ledger_totals(uuid, uuid) FROM PUBLIC;
GRANT USAGE ON SCHEMA gateway TO upmo_runner;
GRANT EXECUTE ON FUNCTION gateway.task_ledger_totals(uuid, uuid) TO upmo_runner;

-- Whether the caller's model spend is open this period: for the workspace and
-- for the person, no effective limit, or spent under it and the last refusal
-- not at it. A month with no spend row yet counts as spent 0. Only a
-- upmo_runner login may ask, and only about its own user. No figure leaves.
-- +goose StatementBegin
CREATE FUNCTION gateway.spend_open(p_user uuid)
RETURNS boolean
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  v_period date := date_trunc('month', now() AT TIME ZONE identity.workspace_time_zone())::date;
BEGIN
  IF session_user <> 'upmo_runner' OR p_user IS NULL
     OR p_user IS DISTINCT FROM NULLIF(current_setting('upmo.user_id', true), '')::uuid THEN
    RAISE EXCEPTION 'gateway: spend open refused' USING ERRCODE = '42501';
  END IF;
  -- LEAST and COALESCE match EffectiveWorkspaceLimit and EffectivePersonLimit.
  RETURN NOT EXISTS (
    SELECT 1
    FROM (VALUES
      ('workspace', NULL::uuid, LEAST(
        (SELECT amount_micro_usd FROM gateway.usage_limits WHERE kind = 'workspace'),
        (SELECT amount_micro_usd FROM gateway.usage_limits WHERE kind = 'ceiling'))),
      ('person', p_user, COALESCE(
        (SELECT amount_micro_usd FROM gateway.usage_limits WHERE kind = 'person' AND subject_id = p_user),
        (SELECT amount_micro_usd FROM gateway.usage_limits WHERE kind = 'person_default')))
    ) AS l (kind, subject_id, amount)
    LEFT JOIN gateway.usage_spend AS s
      ON s.kind = l.kind AND s.subject_id IS NOT DISTINCT FROM l.subject_id AND s.period_start = v_period
    WHERE l.amount IS NOT NULL
      AND (COALESCE(s.spent_micro_usd, 0) >= l.amount OR s.refused_limit_micro_usd = l.amount)
  );
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.spend_open(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.spend_open(uuid) TO upmo_runner;

-- The workspace's spend band this period for any signed-in caller: 'reached'
-- when spent plus held is at the effective workspace limit or the last refusal
-- was at it, '80%' from limit - limit/5 (as LimitThreshold), else 'none',
-- including when there is no limit. Only the band leaves; the figures stay
-- behind usage_spend_select. A period with no spend row counts as 0.
-- +goose StatementBegin
CREATE FUNCTION gateway.workspace_spend_band(p_period_start date)
RETURNS text
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  v_limit bigint;
  v_spent bigint := 0;
  v_held bigint := 0;
  v_refused bigint;
  v_eighty bigint;
BEGIN
  IF NULLIF(current_setting('upmo.user_id', true), '')::uuid IS NULL OR p_period_start IS NULL THEN
    RAISE EXCEPTION 'gateway: workspace spend band refused' USING ERRCODE = '42501';
  END IF;
  -- MIN matches EffectiveWorkspaceLimit.
  SELECT MIN(amount_micro_usd) INTO v_limit
  FROM gateway.usage_limits
  WHERE kind IN ('workspace', 'ceiling') AND subject_id IS NULL;
  IF v_limit IS NULL THEN
    RETURN 'none';
  END IF;
  SELECT s.spent_micro_usd, s.held_micro_usd, s.refused_limit_micro_usd
  INTO v_spent, v_held, v_refused
  FROM gateway.usage_spend AS s
  WHERE s.kind = 'workspace' AND s.subject_id IS NULL AND s.period_start = p_period_start;
  IF NOT FOUND THEN
    v_spent := 0;
    v_held := 0;
    v_refused := NULL;
  END IF;
  -- Compared without adding spent and held, so no sum can overflow.
  IF v_spent >= v_limit OR v_held >= v_limit - v_spent OR v_refused = v_limit THEN
    RETURN 'reached';
  END IF;
  v_eighty := v_limit - (v_limit / 5);
  IF v_limit > 0 AND (v_spent >= v_eighty OR v_held >= v_eighty - v_spent) THEN
    RETURN '80%';
  END IF;
  RETURN 'none';
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.workspace_spend_band(date) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.workspace_spend_band(date) TO upmo_app;

CREATE TABLE gateway.embedding_reindex (
  id bool PRIMARY KEY DEFAULT true CHECK (id),
  run_id uuid NOT NULL,
  account_id uuid NOT NULL,
  model text NOT NULL CHECK (model <> ''),
  state text NOT NULL CHECK (state IN ('running', 'done', 'failed')),
  total bigint NOT NULL DEFAULT 0,
  done bigint NOT NULL DEFAULT 0,
  error text NOT NULL DEFAULT '',
  started_by uuid NOT NULL,
  started_at timestamptz NOT NULL,
  progress_at timestamptz NOT NULL,
  -- The first failed batch since the last stored one; NULL while batches work.
  failing_since timestamptz,
  finished_at timestamptz
);

ALTER TABLE gateway.embedding_reindex ENABLE ROW LEVEL SECURITY;
ALTER TABLE gateway.embedding_reindex FORCE ROW LEVEL SECURITY;

CREATE POLICY embedding_reindex_settings ON gateway.embedding_reindex
  FOR SELECT TO upmo_app
  USING (
    NULLIF(current_setting('upmo.user_id', true), '') IS NOT NULL
    AND COALESCE(
      'settings:manage' = ANY(string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')),
      false
    )
  );
CREATE POLICY embedding_reindex_gateway ON gateway.embedding_reindex
  FOR SELECT TO upmo_gateway USING (true);
GRANT SELECT ON gateway.embedding_reindex TO upmo_app, upmo_gateway;

-- +goose StatementBegin
CREATE FUNCTION gateway.embedding_reindex_size()
RETURNS TABLE (chunks bigint, facts bigint, bytes bigint)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
  IF NULLIF(current_setting('upmo.user_id', true), '') IS NULL OR NOT COALESCE(
    'settings:manage' = ANY(string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')),
    false
  ) THEN
    RAISE EXCEPTION 'gateway: embedding reindex size needs settings:manage' USING ERRCODE = '42501';
  END IF;
  RETURN QUERY
  SELECT
    (SELECT count(*)::bigint FROM knowledge.chunks),
    (SELECT count(*)::bigint FROM memory.facts),
    COALESCE((SELECT sum(octet_length(CASE WHEN context_prefix = '' THEN body ELSE context_prefix || E'\n' || body END)) FROM knowledge.chunks), 0)::bigint
      + COALESCE((SELECT sum(octet_length(left(claim, 4000))) FROM memory.facts), 0)::bigint;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.embedding_reindex_size() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.embedding_reindex_size() TO upmo_app;

-- +goose StatementBegin
CREATE FUNCTION gateway.start_embedding_reindex(p_account uuid, p_model text)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  v_user uuid := NULLIF(current_setting('upmo.user_id', true), '')::uuid;
  v_model text := btrim(COALESCE(p_model, ''));
  v_state text;
  v_inserted boolean := false;
BEGIN
  IF v_user IS NULL OR NOT COALESCE(
    'settings:manage' = ANY(string_to_array(NULLIF(current_setting('upmo.allow', true), ''), ',')),
    false
  ) THEN
    RAISE EXCEPTION 'gateway: starting embedding reindex needs settings:manage' USING ERRCODE = '42501';
  END IF;
  IF v_model = '' OR NOT EXISTS (
    SELECT 1
    FROM gateway.provider_accounts AS a
    WHERE a.id = p_account
      AND a.enabled
      AND (a.house OR a.visibility = 'everyone')
      AND NOT EXISTS (
        SELECT 1 FROM gateway.provider_models AS pm
        WHERE pm.account_id = a.id AND pm.model = v_model AND pm.retired
      )
  ) THEN
    RAISE EXCEPTION 'gateway: embedding reindex account refused'
      USING CONSTRAINT = 'embedding_reindex_account';
  END IF;

  INSERT INTO gateway.embedding_reindex (id, run_id, account_id, model, state, started_by, started_at, progress_at)
  VALUES (true, uuidv7(), p_account, v_model, 'running', v_user, now(), now())
  ON CONFLICT (id) DO NOTHING
  RETURNING true INTO v_inserted;
  SELECT state INTO v_state FROM gateway.embedding_reindex WHERE id FOR UPDATE;
  IF NOT COALESCE(v_inserted, false) AND v_state = 'running' THEN
    RAISE EXCEPTION 'gateway: embedding reindex is already running'
      USING CONSTRAINT = 'embedding_reindex_running';
  END IF;
  IF NOT COALESCE(v_inserted, false) THEN
    UPDATE gateway.embedding_reindex
    SET run_id = uuidv7(), account_id = p_account, model = v_model, state = 'running',
        total = 0, done = 0, error = '', started_by = v_user,
        started_at = now(), progress_at = now(), failing_since = NULL, finished_at = NULL
    WHERE id;
  END IF;
  DELETE FROM knowledge.chunk_vectors_next;
  DELETE FROM memory.fact_vectors_next;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.start_embedding_reindex(uuid, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.start_embedding_reindex(uuid, text) TO upmo_app;

-- The one access rule of a dispatch key read: true only while the caller may
-- still use the account in mode and the account still holds the ref and the
-- endpoint the attempt will use. Person and team are NULL outside person
-- mode. gateway.credential_for_dispatch checks it before it returns the
-- sealed row, and the worker checks it again before it unwraps that row's
-- data key for gateway. Only the owner calls it.
-- +goose StatementBegin
CREATE FUNCTION gateway.dispatch_may_open(
  account uuid, ref text, adapter text, base_url text, plan_kind text,
  mode text, person uuid, team uuid)
RETURNS boolean
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
  IF dispatch_may_open.account IS NULL
     OR dispatch_may_open.adapter IS NULL
     OR dispatch_may_open.base_url IS NULL
     OR dispatch_may_open.plan_kind IS NULL
     OR dispatch_may_open.mode IS NULL
     OR dispatch_may_open.ref IS NULL
     OR dispatch_may_open.ref !~ '^[A-Za-z0-9_]+$'
     OR dispatch_may_open.mode NOT IN ('person', 'byo', 'house', 'workspace', 'reindex')
     OR (dispatch_may_open.mode = 'person' AND dispatch_may_open.person IS NULL)
     OR (dispatch_may_open.mode <> 'person' AND (dispatch_may_open.person IS NOT NULL OR dispatch_may_open.team IS NOT NULL)) THEN
    RETURN false;
  END IF;
  RETURN EXISTS (
    WITH t AS (
      SELECT CASE
        WHEN dispatch_may_open.mode <> 'person' THEN '{}'::uuid[]
        WHEN dispatch_may_open.team IS NULL THEN identity.teams_of(dispatch_may_open.person)
        WHEN dispatch_may_open.team = ANY (identity.teams_of(dispatch_may_open.person)) THEN ARRAY[dispatch_may_open.team]
        ELSE '{}'::uuid[]
      END AS teams
    )
    SELECT 1
    FROM t, gateway.provider_accounts AS a
    WHERE a.id = dispatch_may_open.account
      AND a.credential_ref = dispatch_may_open.ref
      AND a.enabled
      AND a.adapter = dispatch_may_open.adapter
      AND a.base_url = dispatch_may_open.base_url
      AND a.plan_kind = dispatch_may_open.plan_kind
      AND CASE dispatch_may_open.mode
        WHEN 'house' THEN a.house
        WHEN 'byo' THEN NOT a.house
        WHEN 'workspace' THEN a.id = (SELECT account_id FROM identity.embedding_model())
          AND (a.house OR a.visibility = 'everyone')
          AND NOT EXISTS (
            SELECT 1 FROM gateway.provider_models AS pm
            WHERE pm.account_id = a.id AND pm.model = (SELECT model FROM identity.embedding_model()) AND pm.retired
          )
        WHEN 'reindex' THEN a.id = (SELECT account_id FROM gateway.embedding_reindex WHERE id AND state = 'running')
          AND (a.house OR a.visibility = 'everyone')
          AND NOT EXISTS (
            SELECT 1 FROM gateway.provider_models AS pm
            WHERE pm.account_id = a.id
              AND pm.model = (SELECT model FROM gateway.embedding_reindex WHERE id AND state = 'running')
              AND pm.retired
          )
        ELSE identity.can_use(dispatch_may_open.person, t.teams, a.owner_user_id, a.visibility, a.team_ids)
          AND (a.visibility <> 'private' OR identity.member_providers_allowed_for(dispatch_may_open.person))
      END
  );
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.dispatch_may_open(uuid, text, text, text, text, text, uuid, uuid) FROM PUBLIC;

-- The one credential read the gateway has: before every completion request,
-- one statement checks gateway.dispatch_may_open, so the caller may still use
-- the account and the account still holds the ref and the endpoint the
-- attempt will use, and returns the account's visibility, which the attempt
-- is billed by, with the sealed payload (NULL when the key lives in env or
-- Vault). That snapshot is the authorization point. Every refusal is the
-- same marked 42501, so the gateway tells it apart from a missing grant.
-- Inside a definer current_user is the owner, so the caller is checked by
-- its login: the gateway logs in as upmo_gateway.
-- +goose StatementBegin
CREATE FUNCTION gateway.credential_for_dispatch(
  account uuid, ref text, adapter text, base_url text, plan_kind text,
  mode text, person uuid, team uuid)
RETURNS TABLE (via_team uuid, visibility text, ciphertext bytea, nonce bytea)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
  IF session_user <> 'upmo_gateway'
     OR gateway.dispatch_may_open(
       credential_for_dispatch.account, credential_for_dispatch.ref, credential_for_dispatch.adapter,
       credential_for_dispatch.base_url, credential_for_dispatch.plan_kind, credential_for_dispatch.mode,
       credential_for_dispatch.person, credential_for_dispatch.team) IS NOT TRUE THEN
    RAISE EXCEPTION 'gateway: dispatch credential refused' USING ERRCODE = '42501', CONSTRAINT = 'credential_for_dispatch';
  END IF;
  RETURN QUERY
    WITH t AS (
      SELECT CASE
        WHEN credential_for_dispatch.mode <> 'person' THEN '{}'::uuid[]
        WHEN credential_for_dispatch.team IS NULL THEN identity.teams_of(credential_for_dispatch.person)
        WHEN credential_for_dispatch.team = ANY (identity.teams_of(credential_for_dispatch.person)) THEN ARRAY[credential_for_dispatch.team]
        ELSE '{}'::uuid[]
      END AS teams
    )
    SELECT
      CASE WHEN credential_for_dispatch.mode = 'person' AND a.visibility = 'team' THEN
        (SELECT x FROM unnest(a.team_ids) AS x WHERE x = ANY (t.teams) ORDER BY x LIMIT 1)
      END,
      a.visibility,
      c.ciphertext,
      c.nonce
    FROM t, gateway.provider_accounts AS a
    LEFT JOIN gateway.credentials AS c ON c.ref = a.credential_ref
    WHERE a.id = credential_for_dispatch.account
      AND a.credential_ref = credential_for_dispatch.ref;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'gateway: dispatch credential refused' USING ERRCODE = '42501', CONSTRAINT = 'credential_for_dispatch';
  END IF;
END;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid) TO upmo_gateway;

-- +goose Down

DROP FUNCTION IF EXISTS gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid);
DROP FUNCTION IF EXISTS gateway.dispatch_may_open(uuid, text, text, text, text, text, uuid, uuid);
DROP FUNCTION IF EXISTS gateway.embedding_reindex_size();
DROP FUNCTION IF EXISTS gateway.start_embedding_reindex(uuid, text);
DROP TABLE IF EXISTS gateway.embedding_reindex;
DROP FUNCTION IF EXISTS gateway.workspace_spend_band(date);
DROP FUNCTION IF EXISTS gateway.spend_open(uuid);
DROP FUNCTION IF EXISTS gateway.task_ledger_totals(uuid, uuid);
REVOKE USAGE ON SCHEMA gateway FROM upmo_runner;

DROP FUNCTION IF EXISTS gateway.credential_for_sandbox(text, text, bytea);
DROP FUNCTION IF EXISTS gateway.bind_sandbox_credential(text, text, bytea);
DROP FUNCTION IF EXISTS gateway.sandbox_may_open(text, text, bytea);
DROP FUNCTION IF EXISTS gateway.attach_sandbox_credential(uuid, text, bytea);
DROP TABLE IF EXISTS gateway.sandbox_credential_refs;
DROP FUNCTION IF EXISTS gateway.schema_versions();
DROP FUNCTION IF EXISTS gateway.dispatching();

REVOKE ALL ON gateway.usage_daily_state FROM upmo_app;
REVOKE ALL ON gateway.usage_daily FROM upmo_app;
REVOKE ALL ON gateway.usage_spend FROM upmo_app;
REVOKE ALL ON gateway.usage_limits FROM upmo_app;
REVOKE ALL ON gateway.ledger FROM upmo_app;
REVOKE ALL ON gateway.price_tiers FROM upmo_app;
REVOKE ALL ON gateway.prices FROM upmo_app;
REVOKE ALL ON gateway.route_links FROM upmo_app;
REVOKE ALL ON gateway.routes FROM upmo_app;
REVOKE ALL ON gateway.price_overrides FROM upmo_app;
REVOKE ALL ON gateway.account_models_seen FROM upmo_app;
REVOKE ALL ON gateway.credentials FROM upmo_app;
REVOKE ALL ON gateway.provider_models FROM upmo_app;
REVOKE ALL ON gateway.provider_accounts FROM upmo_app;
REVOKE USAGE ON SCHEMA gateway FROM upmo_app;

DROP FUNCTION IF EXISTS gateway.usage_limit_set(text, uuid, bigint);
DROP FUNCTION IF EXISTS gateway.route_has_private_account(uuid);
DROP FUNCTION IF EXISTS gateway.provider_account_used_by_shared_route(uuid);
DROP FUNCTION IF EXISTS gateway.shared_route_name_taken(text, uuid);
DROP FUNCTION IF EXISTS gateway.set_provider_pricing_map(uuid, text, jsonb);

DROP TABLE IF EXISTS gateway.usage_notices;
DROP TABLE IF EXISTS gateway.usage_holds;
DROP TABLE IF EXISTS gateway.usage_spend;
DROP TABLE IF EXISTS gateway.usage_limits;
DROP TABLE IF EXISTS gateway.usage_daily_state;
DROP TABLE IF EXISTS gateway.usage_daily;
DROP TABLE IF EXISTS gateway.ledger;
DROP TABLE IF EXISTS gateway.catalog_meta;
DROP TABLE IF EXISTS gateway.price_tiers;
DROP TABLE IF EXISTS gateway.prices;
DROP TABLE IF EXISTS gateway.tool_bundle_tools;
DROP TABLE IF EXISTS gateway.tool_bundles;
DROP TABLE IF EXISTS gateway.route_links;
DROP TABLE IF EXISTS gateway.routes;
DROP TABLE IF EXISTS gateway.price_overrides;
DROP TABLE IF EXISTS gateway.account_models_seen;
DROP TABLE IF EXISTS gateway.credentials;
DROP TABLE IF EXISTS gateway.provider_models;
DROP TABLE IF EXISTS gateway.provider_accounts;
DROP FUNCTION IF EXISTS gateway.serving();
