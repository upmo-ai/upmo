-- The person's chats are seeded below, so the chat page reads live rows:
--   ...c101  What should the October close check first?  user line, assistant line at $0.0031
--   ...c102  Summarize the supplier prices              assistant line with its last call's context, then one with cost unknown
--   ...c103  New chat                                   empty
--
-- A user line carries no model and no cost, an assistant line names its model,
-- and each line keeps its own time so the order stays stable.

-- The lines are append-only. Reinstate cascades before deleting the chats.
BEGIN;
SET LOCAL session_replication_role = replica;
DELETE FROM chat.lines WHERE chat_id IN (SELECT id FROM chat.chats WHERE owner_user_id = (SELECT person.id FROM identity.users AS person JOIN identity.roles AS role ON role.id = person.role_id WHERE role.key = 'owner'));
SET LOCAL session_replication_role = origin;
DELETE FROM chat.chats WHERE owner_user_id = (SELECT person.id FROM identity.users AS person JOIN identity.roles AS role ON role.id = person.role_id WHERE role.key = 'owner');
COMMIT;

-- Ada's chats. A chat opens private and empty; the titles the list shows are
-- what its first user line says, so the ids alone are fixed here.
BEGIN;
INSERT INTO chat.chats (id, owner_user_id, visibility, created_at) VALUES
  ('e2e00000-0000-7000-8000-00000000c101', (SELECT person.id FROM identity.users AS person JOIN identity.roles AS role ON role.id = person.role_id WHERE role.key = 'owner'), 'private', now() - interval '12 minutes'),
  ('e2e00000-0000-7000-8000-00000000c102', (SELECT person.id FROM identity.users AS person JOIN identity.roles AS role ON role.id = person.role_id WHERE role.key = 'owner'), 'private', now() - interval '18 minutes'),
  ('e2e00000-0000-7000-8000-00000000c103', (SELECT person.id FROM identity.users AS person JOIN identity.roles AS role ON role.id = person.role_id WHERE role.key = 'owner'), 'private', now() - interval '2 hours');

INSERT INTO chat.lines (chat_id, seq, body, role, at, model, tokens, cost_micro_usd) VALUES
  ('e2e00000-0000-7000-8000-00000000c101', 1, 'What should the October close check first?', 'user',
    now() - interval '12 minutes', NULL, 0, NULL),
  ('e2e00000-0000-7000-8000-00000000c101', 2, 'Start with the supplier statements, then reconcile the ledger.', 'assistant',
    now() - interval '11 minutes', 'claude-opus-5-5', 412, 3100),
  ('e2e00000-0000-7000-8000-00000000c102', 1, 'Summarize the supplier prices', 'user',
    now() - interval '18 minutes', NULL, 0, NULL),
  ('e2e00000-0000-7000-8000-00000000c102', 3, 'Prices are stable to the year end; lead times are the open question.', 'assistant',
    now() - interval '17 minutes', 'llama3.3:70b', 58, NULL);

-- The one line that knows its context: 41,000 of a 200,000 window.
INSERT INTO chat.lines (chat_id, seq, body, role, at, model, tokens, input_tokens, output_tokens, cache_read, cache_write, reasoning,
  cost_micro_usd, price_source, context_window, context_tokens) VALUES
  ('e2e00000-0000-7000-8000-00000000c102', 2, 'I read the price lists first.', 'assistant',
    now() - interval '17 minutes 30 seconds', 'claude-opus-5-5', 41000, 40000, 1000, 0, 0, 200, 2000, 'provider', 200000, 41000);
COMMIT;
