import { Text, VisuallyHidden } from "@mantine/core";
import { ApprovalCard, Checkbox } from "@upmo-ai/components";
import { useEffect, useRef, useState } from "react";

import type { ChatHold } from "./types";

/**
 * The calls a reply waits on, each with its whole preview as text. Mount it
 * keyed by the hold id, so the checkbox starts unticked for every new hold.
 */
export function HoldCard({
  hold,
  busy,
  onApprove,
  onDeny,
}: {
  hold: ChatHold;
  busy: boolean;
  onApprove: (allowForChat: boolean) => void;
  onDeny: () => void;
}) {
  const [allow, setAllow] = useState(false);
  return (
    <ApprovalCard
      action={hold.action}
      busy={busy}
      onApprove={() => onApprove(hold.can_allow_for_chat && allow)}
      onDeny={onDeny}
    >
      {hold.calls.map((call) => (
        <div key={call.call_id} className="chat-hold-call">
          <Text size="sm" className="chat-hold-action">
            {call.action}
          </Text>
          <div className="chat-hold-preview">{call.preview}</div>
          {call.untrusted_origin === true ? (
            <Text size="sm" className="chat-hold-warning">
              This came from content the chat read. Check it before you approve.
            </Text>
          ) : null}
        </div>
      ))}
      {hold.can_allow_for_chat ? (
        <Checkbox
          label="Also allow these actions for this chat"
          checked={allow}
          onChange={(event) => setAllow(event.currentTarget.checked)}
        />
      ) : null}
    </ApprovalCard>
  );
}

/**
 * Announces a hold as it arrives. The card is a labeled group, not an alert,
 * so screen readers hear it from here. Render it outside the thread's log.
 */
export function HoldAnnouncer({ hold }: { hold: ChatHold | undefined }) {
  const seen = useRef<string | undefined>(undefined);
  const [message, setMessage] = useState("");

  useEffect(() => {
    if (!hold || hold.id === seen.current) return;
    seen.current = hold.id;
    setMessage(`Approval needed: ${hold.action}`);
  }, [hold]);

  return (
    <VisuallyHidden role="status" aria-live="polite" aria-atomic="true">
      {message}
    </VisuallyHidden>
  );
}
