-- Keep the embedded catalog snapshot in an e2e stack, so the worker never
-- fetches https://models.dev/api.json. e2e/ensure-brain.sh runs this against
-- the e2e compose project only, after migrate seeds the snapshot and before
-- the worker starts. The worker skips a refresh while the last attempt is less
-- than 24 hours old, so a last attempt 10 years ahead stops every refresh.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM gateway.catalog_meta WHERE refreshed_at IS NOT NULL) THEN
    RAISE EXCEPTION 'e2e catalog: this stack already fetched the live catalog; remove the stack and run again';
  END IF;
  UPDATE gateway.catalog_meta
  SET last_attempt_at = now() + interval '10 years'
  WHERE id = 1;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'e2e catalog: no catalog_meta row';
  END IF;
END
$$;
