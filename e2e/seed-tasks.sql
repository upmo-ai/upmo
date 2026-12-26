-- Give the e2e person a fixed set of tasks to browse. e2e/ensure-brain.sh runs
-- this against the e2e compose project only, right after e2e/reset.sql, so
-- every run starts from the same list. It is safe to run again: it first
-- deletes every task the e2e person owns (the e2e database holds nothing else
-- of theirs), then inserts the set below.
--
-- Rows go in the way the brain writes them, so every constraint and trigger in
-- internal/tasks/migrations still applies: each task opens with an `open`
-- event, every status change follows an event whose edge matches, a task is
-- Done only with a passing check batch, a result is written while the task is
-- Working or Verifying, and a subtask draws its budget from its parent.
--
--   ...0001  Sort the morning mail            Working (Working), one chat line
--   ...0002  Plan the launch email            Working (Planning)
--   ...0003  Email the supplier statements    Needs approval, one pending approval
--   ...0004  Close the week for Kodeeo        Failed, with a cause
--   ...0005  Close the books for October      Working, parent of 0006 and 0007
--   ...0006  Reconcile the accounts           Done, with a {summary, detail} result
--   ...0007  Draft the October summary        Working
--   ...0008  Draft the renewal notice         Needs approval, one pending approval
--   ...0009  Confirm the invoice currency     Needs approval, one pending question
--
-- The e2e person's own provider accounts are cleared as well (not seeded), so
-- the providers check always starts from an empty list.
--
-- Each waiting task also gets its pending approval and the person their
-- notifications, so the approval card and the bell have live rows to show. Both
-- go in the way the brain writes them: an approval is pending and owned by the
-- one who decides, and a notification is one of proposal, question, finished or
-- failed, about a task or about nothing.
--
-- The address is sealed, so the e2e person is found as the single bootstrapped
-- owner (e2e/reset.sql has already checked there is exactly one).
SELECT person.id::text AS ada
FROM identity.users AS person
JOIN identity.roles AS role ON role.id = person.role_id
WHERE role.key = 'owner' \gset

-- Keep auto-run tasks open while flows.mjs checks the browser controls. The
-- real brain still admits runs and enqueues turns in this isolated database.
BEGIN;
INSERT INTO platform.river_queue (name, paused_at) VALUES ('task_run', now())
ON CONFLICT (name) DO UPDATE SET paused_at = EXCLUDED.paused_at;
SELECT pg_notify('platform.river_control', '{"action":"pause","queue":"task_run"}');
COMMIT;

-- Delete first. The event tables refuse deletes, so this transaction turns
-- triggers off (superuser only). Nothing is inserted here.
BEGIN;
SET LOCAL session_replication_role = replica;
CREATE TEMP TABLE mine ON COMMIT DROP AS
  SELECT id FROM tasks.tasks WHERE owner_user_id = :'ada'::uuid;
DELETE FROM tasks.automation_fires WHERE task_id IN (SELECT id FROM mine);
DELETE FROM tasks.run_events WHERE run_id IN (SELECT id FROM tasks.runs WHERE task_id IN (SELECT id FROM mine));
DELETE FROM tasks.runs WHERE task_id IN (SELECT id FROM mine);
DELETE FROM tasks.checks WHERE task_id IN (SELECT id FROM mine);
DELETE FROM tasks.chat_events WHERE task_id IN (SELECT id FROM mine);
DELETE FROM tasks.task_events WHERE task_id IN (SELECT id FROM mine);
-- Replica mode skips ON DELETE CASCADE, so the live rows go by hand.
DELETE FROM tasks.live_turns WHERE task_id IN (SELECT id FROM mine);
DELETE FROM tasks.approvals WHERE task_id IN (SELECT id FROM mine);
-- The shares of the seeded tasks live in identity, not under the task rows,
-- so they go too: the e2e flow shares one of these tasks and puts it back.
DELETE FROM identity.shares
WHERE object_type = 'chat' AND object_id::text LIKE 'e2e00000-0000-7000-8000-%';
DELETE FROM identity.shares
WHERE object_type = 'task'
  AND (object_id IN (SELECT id FROM mine) OR object_id::text LIKE 'e2e00000-0000-7000-8000-%');
DELETE FROM tasks.tasks WHERE id IN (SELECT id FROM mine);
-- Chat lines are append-only through chat.keep_line, so they
-- go in the same replica-mode transaction.
DELETE FROM chat.lines WHERE chat_id IN (SELECT id FROM chat.chats WHERE owner_user_id = :'ada'::uuid);
DELETE FROM chat.chats WHERE owner_user_id = :'ada'::uuid;
COMMIT;

-- The e2e person's own provider accounts go too, with their models and sealed
-- keys, so e2e/providers.mjs starts from an empty list on every run. The
-- gateway tables are under forced row security, which a superuser bypasses.
-- The keys go first: they are found through the accounts' credential refs.
BEGIN;
DELETE FROM gateway.credentials
WHERE ref IN (SELECT credential_ref FROM gateway.provider_accounts WHERE owner_user_id = :'ada'::uuid);
DELETE FROM gateway.provider_models
WHERE account_id IN (SELECT id FROM gateway.provider_accounts WHERE owner_user_id = :'ada'::uuid);
DELETE FROM gateway.provider_accounts WHERE owner_user_id = :'ada'::uuid;
COMMIT;

-- Every test user's saved chat default goes too, so a models flow that
-- stopped half way never leaves the next flows off automatic chat routing.
-- chat.defaults is under forced row security, which a superuser bypasses.
DELETE FROM chat.defaults WHERE user_id IN (SELECT id FROM identity.users);

-- The bell's rows are seeded below, so the old ones go first, dismissed or not.
DELETE FROM notices.notifications WHERE user_id = :'ada'::uuid;

-- Insert with every trigger on.
BEGIN;

-- One status change: the event first, then the task row that follows it.
CREATE FUNCTION pg_temp.step(p_task uuid, p_kind text, p_from text, p_to text, p_at timestamptz)
RETURNS void
LANGUAGE plpgsql
AS $$
BEGIN
  INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor, at)
  SELECT p_task, COALESCE(MAX(event.seq), 0) + 1, p_from, p_to, p_kind, 'person', p_at
  FROM tasks.task_events AS event
  WHERE event.task_id = p_task;
  UPDATE tasks.tasks SET status = p_to, updated_at = p_at WHERE id = p_task;
END;
$$;

-- A task is born Preparing, with its open event at seq 1.
CREATE FUNCTION pg_temp.open_task(
  p_task uuid, p_person uuid, p_parent uuid, p_goal text, p_budget bigint, p_spent bigint, p_at timestamptz)
RETURNS void
LANGUAGE plpgsql
AS $$
BEGIN
  INSERT INTO tasks.tasks (id, owner_user_id, parent_id, goal, status, budget, spent, updated_at)
  VALUES (p_task, p_person, p_parent, p_goal, 'Preparing', p_budget, p_spent, p_at);
  INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor, at)
  VALUES (p_task, 1, '', 'Preparing', 'open', 'person', p_at);
END;
$$;

-- The helper calls return rows nobody needs.
\o /dev/null

-- 0001: Working, with a chat line between its events.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000001', :'ada'::uuid, NULL,
  'Sort the morning mail', 2000000, 450000, now() - interval '65 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000001', 'plan', 'Preparing', 'Planning', now() - interval '64 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000001', 'advance', 'Planning', 'Working', now() - interval '63 minutes');
INSERT INTO tasks.chat_events (task_id, seq, body, at)
VALUES ('e2e00000-0000-7000-8000-000000000001', 1, 'Read the support mailbox first.', now() - interval '60 minutes');

-- 0002: Planning.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000002', :'ada'::uuid, NULL,
  'Plan the launch email', 3000000, 0, now() - interval '55 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000002', 'plan', 'Preparing', 'Planning', now() - interval '54 minutes');

-- 0003: Needs approval, paused from Working.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000003', :'ada'::uuid, NULL,
  'Email the supplier statements', 5000000, 2100000, now() - interval '50 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000003', 'plan', 'Preparing', 'Planning', now() - interval '49 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000003', 'advance', 'Planning', 'Working', now() - interval '48 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000003', 'pause', 'Working', 'Needs approval', now() - interval '47 minutes');

-- 0004: Failed. The only cause the schema allows is a canceled parent, and it
-- may be set once the task is Failed.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000004', :'ada'::uuid, NULL,
  'Close the week for Kodeeo Limited', 5000000, 850000, now() - interval '45 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000004', 'advance', 'Preparing', 'Working', now() - interval '44 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000004', 'fail', 'Working', 'Failed', now() - interval '43 minutes');
UPDATE tasks.tasks SET cause = 'parent_canceled' WHERE id = 'e2e00000-0000-7000-8000-000000000004';

-- 0005: the parent. The done child settles 1200000 of spend onto it and releases
-- 3000000 of hold. The working child then holds 2000000. Final parent: budget
-- 10000000, spent 1200000, held 2000000, paused false.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000005', :'ada'::uuid, NULL,
  'Close the books for October', 10000000, 0, now() - interval '40 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000005', 'plan', 'Preparing', 'Planning', now() - interval '39 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000005', 'advance', 'Planning', 'Working', now() - interval '38 minutes');

-- 0006: Done. The result is written while the task is Verifying, then a passing
-- check batch, then the pass into Done. The Done update does not change result.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000006', :'ada'::uuid, 'e2e00000-0000-7000-8000-000000000005',
  'Reconcile the accounts', 3000000, 1200000, now() - interval '37 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000006', 'advance', 'Preparing', 'Working', now() - interval '36 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000006', 'advance', 'Working', 'Verifying', now() - interval '35 minutes');
UPDATE tasks.tasks
SET result = '{"summary": "The accounts reconcile.", "detail": "All 31 ledger entries matched the bank statement."}'
WHERE id = 'e2e00000-0000-7000-8000-000000000006';
INSERT INTO tasks.checks (task_id, batch, seq, name, code, at)
VALUES ('e2e00000-0000-7000-8000-000000000006', 1, 1, 'ledger reconciles', 0, now() - interval '34 minutes');
INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor, at)
VALUES ('e2e00000-0000-7000-8000-000000000006', 4, 'Verifying', 'Done', 'pass', 'person', now() - interval '33 minutes');
UPDATE tasks.tasks
SET status = 'Done',
    passes = true,
    updated_at = now() - interval '33 minutes'
WHERE id = 'e2e00000-0000-7000-8000-000000000006';

-- 0007: Working.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000007', :'ada'::uuid, 'e2e00000-0000-7000-8000-000000000005',
  'Draft the October summary', 2000000, 200000, now() - interval '32 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000007', 'advance', 'Preparing', 'Working', now() - interval '31 minutes');
-- A line its parent sent.
INSERT INTO tasks.chat_events (task_id, seq, body, from_parent, at)
VALUES ('e2e00000-0000-7000-8000-000000000007', 1, 'Use the October ledger.', true, now() - interval '30 minutes');

-- 0008: Needs approval, paused from Working, so a denial also has a task to resume.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000008', :'ada'::uuid, NULL,
  'Draft the renewal notice', 3000000, 300000, now() - interval '30 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000008', 'plan', 'Preparing', 'Planning', now() - interval '29 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000008', 'advance', 'Planning', 'Working', now() - interval '28 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000008', 'pause', 'Working', 'Needs approval', now() - interval '27 minutes');

-- 0009: Needs approval, held from Working by an ask_person question, so the
-- answer returns it to Working.
SELECT pg_temp.open_task('e2e00000-0000-7000-8000-000000000009', :'ada'::uuid, NULL,
  'Confirm the invoice currency', 3000000, 300000, now() - interval '25 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000009', 'plan', 'Preparing', 'Planning', now() - interval '24 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000009', 'advance', 'Planning', 'Working', now() - interval '23 minutes');
SELECT pg_temp.step('e2e00000-0000-7000-8000-000000000009', 'hold', 'Working', 'Needs approval', now() - interval '22 minutes');

-- One pending approval for each waiting task, the way the brain's run asks:
-- owned by the one who decides, with the action the card shows. The decide_once
-- trigger only guards updates, so a pending insert needs no tricks.
-- The email holds one call as the batch hold stores it, so the card shows
-- what will run.
INSERT INTO tasks.approvals (id, task_id, user_id, tool, reason, action, calls, created_at) VALUES
  ('e2e00000-0000-7000-8000-00000000a003', 'e2e00000-0000-7000-8000-000000000003', :'ada'::uuid,
    'smtp', 'ask', 'Email the October supplier statements to ap@supplier.example',
    ARRAY['{"call_id":"e2e-call-a003","tool_name":"smtp","op":"change","arguments":{"to":"ap@supplier.example","subject":"October supplier statements"},"action":"Email the October supplier statements to ap@supplier.example","preview":"to: ap@supplier.example\nsubject: October supplier statements","untrusted_origin":false}'::jsonb],
    now() - interval '46 minutes');
INSERT INTO tasks.approvals (id, task_id, user_id, tool, reason, action, created_at) VALUES
  ('e2e00000-0000-7000-8000-00000000a008', 'e2e00000-0000-7000-8000-000000000008', :'ada'::uuid,
    'smtp', 'ask', 'Send the renewal notice to billing@registrar.example', now() - interval '26 minutes');

-- The question carries its full text as the preview and came from content the
-- task read, so the card shows the warning.
INSERT INTO tasks.approvals (id, task_id, user_id, tool, reason, action, preview, from_status, untrusted_origin, created_at) VALUES
  ('e2e00000-0000-7000-8000-00000000a009', 'e2e00000-0000-7000-8000-000000000009', :'ada'::uuid,
    'ask_person', 'question', 'Which currency should the October invoices use?',
    'Which currency should the October invoices use?' || E'\n' || 'The supplier quotes in EUR and USD.',
    'Working', true, now() - interval '20 minutes');

-- The bell's notifications: finished, failed and paused are about seeded
-- tasks, a proposal and a spend limit notice are about no task (the table's
-- CHECK says so for a proposal), and none is dismissed. The rows the task
-- trigger wrote for the seeded tasks go first, so these are the only ones.
DELETE FROM notices.notifications WHERE user_id = :'ada'::uuid;
INSERT INTO notices.notifications (id, user_id, kind, title, task_id, created_at) VALUES
  ('e2e00000-0000-7000-8000-00000000b001', :'ada'::uuid, 'failed', 'The weekly close failed',
    'e2e00000-0000-7000-8000-000000000004', now() - interval '43 minutes'),
  ('e2e00000-0000-7000-8000-00000000b002', :'ada'::uuid, 'finished', 'The accounts are reconciled',
    'e2e00000-0000-7000-8000-000000000006', now() - interval '33 minutes'),
  ('e2e00000-0000-7000-8000-00000000b003', :'ada'::uuid, 'proposal', 'Archive the October statements',
    NULL, now() - interval '21 minutes'),
  ('e2e00000-0000-7000-8000-00000000b004', :'ada'::uuid, 'question', 'Renew the domain before Friday?',
    NULL, now() - interval '20 minutes'),
  ('e2e00000-0000-7000-8000-00000000b005', :'ada'::uuid, 'limit_reached',
    'Your $50.00 monthly spend limit is reached. It resets on January 1.', NULL, now() - interval '19 minutes'),
  ('e2e00000-0000-7000-8000-00000000b006', :'ada'::uuid, 'paused', 'Plan the launch email',
    'e2e00000-0000-7000-8000-000000000002', now() - interval '18 minutes');

\o
COMMIT;
