import { Group, Text, VisuallyHidden } from "@mantine/core";
import { ApprovalCard as UpmoApprovalCard, Button, Icon, Textarea } from "@upmo-ai/components";
import { useEffect, useId, useRef, useState } from "react";

import {
  APPROVALS_KEY,
  TASKS_KEY,
  useApi,
  useWrite,
  type Approval,
} from "../../app/api";

function approvalAction({ action, reason }: Approval) {
  return reason === "plan" ? `Approve the plan: ${action}` : action;
}

const reasonSentences = new Map([
  ["plan", "The plan needs approval before work starts."],
  ["question", "The agent asked a question."],
  ["ask", "The agent wants to make a change that needs approval."],
  ["failing", "The checks failed 3 times."],
  ["stalled", "The task stalled on the same problem after a new plan."],
  ["review_limit", "The review still finds blocking issues after 3 rounds."],
  ["unknown", "The checks could not decide every criterion."],
]);

/** Why a task waits, in one sentence, for any reason the brain sends. */
function reasonSentence(reason: string) {
  return reasonSentences.get(reason) ?? "The task needs approval to go on.";
}

const approveWarning = "This came from content the task read. Check it before you approve.";

/** Why the approval waits, then what will run, all as plain text. */
function ApprovalDetail({ approval }: { approval: Approval }) {
  const warning = <Text size="sm" className="chat-hold-warning">{approveWarning}</Text>;
  return (
    <>
      <Text size="sm">{reasonSentence(approval.reason)}</Text>
      {approval.calls.length > 0 ? (
        approval.calls.map((call, index) => (
          <div key={`${index}:${call.callId}`} className="chat-hold-call">
            <Text size="sm" className="chat-hold-action">
              {call.action}
            </Text>
            {call.preview ? <div className="chat-hold-preview">{call.preview}</div> : null}
            {call.untrustedOrigin ? warning : null}
          </div>
        ))
      ) : (
        <>
          {approval.preview ? <div className="chat-hold-preview">{approval.preview}</div> : null}
          {approval.untrustedOrigin ? warning : null}
        </>
      )}
    </>
  );
}

/** The preview without the question the card's title already shows. */
function questionDetail(approval: Approval): string {
  const title = approvalAction(approval).trim();
  const preview = approval.preview.trim();
  if (preview === title) return "";
  return preview.startsWith(`${title}\n`) ? preview.slice(title.length).trim() : approval.preview;
}

/** The longest answer the brain takes, in runes (domain.ChatRunes). */
const ANSWER_LIMIT = 4000;

export function ApprovalCard({ approval }: { approval: Approval }) {
  if (approval.reason === "question") return <QuestionCard approval={approval} />;
  if (approval.reason === "plan") return <PlanApprovalCard approval={approval} />;
  if (CHECK_HOLDS.has(approval.reason)) return <CheckHoldCard approval={approval} />;
  return <DecisionCard approval={approval} />;
}

/** Holds the owner decides after the checks; the action already says why. */
const CHECK_HOLDS = new Set(["failing", "stalled", "review_limit", "unknown"]);

/** A check hold: try again with an optional note for the agent, or fail the task. */
function CheckHoldCard({ approval }: { approval: Approval }) {
  const api = useApi();
  const [note, setNote] = useState("");
  const approve = useWrite(
    (text: string | undefined) => api.approvals.approve(approval.id, text),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Trying again." },
  );
  const deny = useWrite(
    () => api.approvals.deny(approval.id),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Task marked failed." },
  );

  return (
    <UpmoApprovalCard
      action={approval.action}
      description="Try again to let the agent fix it, or fail the task."
      approveLabel="Try again"
      denyLabel="Fail task"
      busy={approve.isPending || deny.isPending}
      onApprove={() => approve.mutate(note.trim() || undefined)}
      onDeny={() => deny.mutate()}
    >
      <Textarea
        label="Note for the agent (optional)"
        maxLength={ANSWER_LIMIT}
        value={note}
        onChange={(event) => setNote(event.currentTarget.value)}
      />
    </UpmoApprovalCard>
  );
}

/** A plan to approve, or to deny with an optional word on what should change. */
function PlanApprovalCard({ approval }: { approval: Approval }) {
  const api = useApi();
  const [note, setNote] = useState("");
  const approve = useWrite(
    () => api.approvals.approve(approval.id),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Approved." },
  );
  const deny = useWrite(
    (text: string | undefined) => api.approvals.deny(approval.id, text),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Denied." },
  );

  return (
    <UpmoApprovalCard
      action={approvalAction(approval)}
      description="Read the plan below, then approve it or say what should change."
      busy={approve.isPending || deny.isPending}
      onApprove={() => approve.mutate()}
      onDeny={() => deny.mutate(note.trim() || undefined)}
    >
      <ApprovalDetail approval={approval} />
      <Textarea
        label="What should change?"
        maxLength={ANSWER_LIMIT}
        value={note}
        onChange={(event) => setNote(event.currentTarget.value)}
      />
    </UpmoApprovalCard>
  );
}

function DecisionCard({ approval }: { approval: Approval }) {
  const api = useApi();
  const approve = useWrite(
    () => api.approvals.approve(approval.id),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Approved." },
  );
  const deny = useWrite(
    () => api.approvals.deny(approval.id),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Denied." },
  );

  return (
    <UpmoApprovalCard
      action={approvalAction(approval)}
      busy={approve.isPending || deny.isPending}
      onApprove={() => approve.mutate()}
      onDeny={() => deny.mutate()}
    >
      <ApprovalDetail approval={approval} />
    </UpmoApprovalCard>
  );
}

/** What a viewer who is not the owner sees while the task waits: why, and no decision. */
export function WaitingCard({ reason }: { reason: string }) {
  const titleId = useId();
  return (
    <div className="upmo-approval upmo-tone-attention" role="group" aria-labelledby={titleId}>
      <span className="upmo-approval__icon" aria-hidden="true">
        <Icon concept="action.approve" size={16} />
      </span>
      <div className="upmo-approval__body">
        <div className="upmo-approval__title" id={titleId}>
          Waiting for the task owner
        </div>
        <div className="upmo-approval__extra">
          <Text size="sm">{reasonSentence(reason)}</Text>
        </div>
      </div>
    </div>
  );
}

/** Announces the WaitingCard when it appears after the first render, as ApprovalAnnouncer does. */
export function WaitingAnnouncer({ reason }: { reason: string | null }) {
  const seen = useRef<string | null | undefined>(undefined);
  const [message, setMessage] = useState("");

  useEffect(() => {
    const previous = seen.current;
    seen.current = reason;
    if (previous === undefined || reason === null) return;
    setMessage(`Waiting for the task owner: ${reasonSentence(reason)}`);
  }, [reason]);

  return (
    <VisuallyHidden role="status" aria-live="polite" aria-atomic="true">
      {message}
    </VisuallyHidden>
  );
}

/**
 * A question the task asked its owner. Built from house parts, not the house
 * ApprovalCard, because that card cannot disable its approve button while the
 * answer is empty. Same look and the same labeled group.
 */
function QuestionCard({ approval }: { approval: Approval }) {
  const api = useApi();
  const titleId = useId();
  const [answer, setAnswer] = useState("");
  const send = useWrite(
    (text: string) => api.approvals.approve(approval.id, text),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Reply sent." },
  );
  const decline = useWrite(
    () => api.approvals.deny(approval.id),
    [APPROVALS_KEY, TASKS_KEY],
    { done: "Question declined." },
  );
  const busy = send.isPending || decline.isPending;
  const trimmed = answer.trim();
  const detail = questionDetail(approval);

  return (
    <div className="upmo-approval upmo-tone-attention" role="group" aria-labelledby={titleId}>
      <span className="upmo-approval__icon" aria-hidden="true">
        <Icon concept="action.approve" size={16} />
      </span>
      <div className="upmo-approval__body">
        <div className="upmo-approval__title" id={titleId}>
          {approvalAction(approval)}
        </div>
        <div className="upmo-approval__extra">
          {detail ? <div className="chat-hold-preview">{detail}</div> : null}
          {approval.untrustedOrigin === true ? (
            <Text size="sm" className="chat-hold-warning">
              This came from content the task read. Check it before you answer.
            </Text>
          ) : null}
          <Textarea
            label="Your answer"
            maxLength={ANSWER_LIMIT}
            value={answer}
            onChange={(event) => setAnswer(event.currentTarget.value)}
          />
        </div>
        <Group gap="xs" mt="xs">
          <Button
            type="button"
            size="sm"
            loading={send.isPending}
            disabled={busy || trimmed === ""}
            onClick={() => send.mutate(trimmed)}
          >
            Send answer
          </Button>
          <Button type="button" size="sm" variant="default" disabled={busy} onClick={() => decline.mutate()}>
            Decline
          </Button>
        </Group>
      </div>
    </div>
  );
}

/**
 * Announces approvals that arrive after the first render. The cards are
 * labeled groups, not alerts, so screen readers hear new ones from here.
 * Pass undefined until the approvals have loaded.
 */
export function ApprovalAnnouncer({ pending }: { pending: Approval[] | undefined }) {
  const seen = useRef<Set<string> | null>(null);
  const [message, setMessage] = useState("");

  useEffect(() => {
    if (!pending) return;
    const previous = seen.current;
    seen.current = new Set(pending.map((item) => item.id));
    if (!previous) return;
    const fresh = pending.filter((item) => !previous.has(item.id));
    if (fresh.length > 0) {
      setMessage(fresh.map((item) => `Approval needed: ${approvalAction(item)}`).join(". "));
    }
  }, [pending]);

  return (
    <VisuallyHidden role="status" aria-live="polite" aria-atomic="true">
      {message}
    </VisuallyHidden>
  );
}
