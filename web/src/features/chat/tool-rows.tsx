import { useState } from "react";

import type { ChatTurn } from "./types";

function ToolRow({ turn }: { turn: ChatTurn }) {
  const [open, setOpen] = useState(false);
  const blocked = turn.role === "blocked";
  const status = blocked ? "Blocked" : turn.role === "simulated" ? "Reused earlier result" : turn.is_error ? "Error" : "Done";
  const action = turn.output_hidden ? turn.tool_name : turn.action;
  const output = turn.output_hidden ? "Output hidden" : turn.output;
  return (
    <div className="chat-tool-row">
      <button type="button" aria-expanded={open} onClick={() => setOpen(!open)}>
        <strong>{turn.tool_name}</strong>
        {action !== turn.tool_name ? <span>{action}</span> : null}
        <span className="chat-tool-status">{status}</span>
      </button>
      {blocked ? (
        <div>
          <div>{turn.output_hidden ? "Reason hidden" : turn.reason}</div>
          {turn.tainted ? <div>This chat had read untrusted content</div> : null}
        </div>
      ) : null}
      {open && !turn.output_hidden && turn.preview ? <div>{turn.preview}</div> : null}
      {open && !blocked && output ? <div>{output}</div> : null}
    </div>
  );
}

export function ToolRows({ turns }: { turns?: ChatTurn[] }) {
  return turns?.map((turn) => <ToolRow key={turn.seq} turn={turn} />);
}
