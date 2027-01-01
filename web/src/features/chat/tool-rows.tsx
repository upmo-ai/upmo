import { Tooltip, VisuallyHidden } from "@mantine/core";
import { IconAlertTriangle, IconBooks, IconBrain, IconCheck, IconLock, IconRepeat, IconTool } from "@tabler/icons-react";
import { useState } from "react";

import type { ChatTurn } from "./types";

const toolIcons: Record<string, typeof IconTool> = { search_memory: IconBrain, search_knowledge: IconBooks };

const tooltipProps = {
  position: "bottom",
  openDelay: 400,
  withinPortal: true,
  events: { hover: true, focus: true, touch: false },
} as const;

const capitalize = (word: string) => word.charAt(0).toUpperCase() + word.slice(1);

// The server writes "<op> <tool_name>" or "<op> <tool_name> (<args>)"; anything else is shown whole.
function toolArgs(name: string, action: string) {
  const [op, actionName] = action.split(" ", 2);
  if (actionName !== name) return action;
  return action.slice(`${op} ${name}`.length).trim().replace(/^\(|\)$/g, "");
}

function ToolRow({ turn }: { turn: ChatTurn }) {
  const [open, setOpen] = useState(false);
  const [focused, setFocused] = useState(false);
  const blocked = turn.role === "blocked";
  const status = blocked ? "Blocked" : turn.role === "simulated" ? "Reused" : turn.is_error ? "Error" : "Done";
  const StatusIcon = blocked ? IconLock : turn.role === "simulated" ? IconRepeat : turn.is_error ? IconAlertTriangle : IconCheck;
  const ToolIcon = toolIcons[turn.tool_name] ?? IconTool;
  const args = turn.output_hidden ? "" : toolArgs(turn.tool_name, turn.action);
  const output = turn.output_hidden ? "Output hidden" : turn.output;
  // "search_memory" reads as the verb "Search" on the object "Memory".
  const [verb = "", ...rest] = turn.tool_name.split("_");
  const object = capitalize(rest.join(" "));
  // The icons are not focusable, so the row's keyboard focus opens their tooltips; undefined leaves hover in charge.
  const opened = focused || undefined;
  const toolIcon = (
    <span className="chat-tool-icon">
      <ToolIcon size={14} stroke={1.75} aria-hidden="true" />
      {object ? <VisuallyHidden>{object}</VisuallyHidden> : null}
    </span>
  );
  return (
    <div className="chat-tool-row">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        onFocus={(event) => setFocused(event.currentTarget.matches(":focus-visible"))}
        onBlur={() => setFocused(false)}
      >
        {object ? <Tooltip label={object} opened={opened} {...tooltipProps}>{toolIcon}</Tooltip> : toolIcon}
        <strong>{capitalize(verb)}</strong>
        {args ? <span>{args}</span> : null}
        <Tooltip label={status} opened={opened} {...tooltipProps}>
          <span className="chat-tool-status">
            <StatusIcon size={14} stroke={1.75} aria-hidden="true" />
            <VisuallyHidden>{status}</VisuallyHidden>
          </span>
        </Tooltip>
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
