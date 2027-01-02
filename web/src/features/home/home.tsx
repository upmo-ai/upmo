import { Anchor, Group, Stack, Text, Title } from "@mantine/core";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { Button, StatusAlert } from "@upmo-ai/components";

import {
  NOTIFICATIONS_KEY,
  agentsQueryKey,
  approvalsQueryKey,
  notificationsQueryKey,
  providersQueryKey,
  tasksQueryKey,
  useApi,
  useWrite,
} from "../../app/api";
import { useLivePollMs } from "../../app/account-stream";
import { Section } from "../../ui/section";
import { pickableAgents } from "../chat/picks";
import { NOTIFICATION_LIMIT } from "../notifications/types";
import { ApprovalAnnouncer, ApprovalCard } from "../tasks/approval-card";
import { NewTaskDialog, type StartProposal } from "../tasks/new-task-dialog";
import { TaskTile, pendingFor } from "../tasks/tasks";

const shown = 5;

function Part({ title, children }: { title: string; children: ReactNode }) {
  const id = useId();
  return (
    <Stack component="section" gap="sm" aria-labelledby={id}>
      <Title order={2} id={id}>{title}</Title>
      {children}
    </Stack>
  );
}

function ReadFailed({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <StatusAlert
      tone="critical"
      actions={
        <Button type="button" size="xs" variant="default" onClick={onRetry}>
          Retry
        </Button>
      }
    >
      {message}
    </StatusAlert>
  );
}

export function HomePage() {
  const api = useApi();
  const livePollMs = useLivePollMs();
  const heading = useRef<HTMLHeadingElement>(null);
  const dismissButtons = useRef(new Map<string, HTMLButtonElement>());
  const [starting, setStarting] = useState<StartProposal>();
  const moved = useRef<{ gone: string; next?: string }>(undefined);
  const live = { refetchInterval: livePollMs, refetchOnWindowFocus: "always" } as const;
  const tasks = useQuery({ queryKey: tasksQueryKey(), queryFn: () => api.listTasks(), ...live });
  const approvals = useQuery({ queryKey: approvalsQueryKey(), queryFn: () => api.approvals.list(), ...live });
  // The bell's key and limit, so the two share one cache entry.
  const notifications = useQuery({
    queryKey: notificationsQueryKey(),
    queryFn: () => api.listNotifications({ limit: NOTIFICATION_LIMIT + 1 }),
    ...live,
  });
  const providers = useQuery({ queryKey: providersQueryKey(), queryFn: () => api.providers.list() });
  const agents = useQuery({ queryKey: agentsQueryKey(), queryFn: () => api.agents.list() });

  const pending = pendingFor(approvals.data);
  const proposals = (notifications.data ?? []).slice(0, NOTIFICATION_LIMIT).filter((note) => note.kind === "proposal");
  const all = tasks.data ?? [];
  const carded = new Set(pending.map((approval) => approval.taskId));
  const ended = (status: string) => status === "Done" || status === "Failed";
  const underway = all.filter((task) => !ended(task.status) && !carded.has(task.id)).slice(0, shown);
  const recent = all.filter((task) => ended(task.status)).slice(0, shown);

  const dismiss = useWrite((id: string) => api.dismissNotification(id), [NOTIFICATIONS_KEY], {
    done: "Notification dismissed.",
    onSuccess: (_, id) => {
      const at = proposals.findIndex((note) => note.id === id);
      moved.current = { gone: id, next: proposals[at + 1]?.id };
    },
  });

  // Focus waits until a render no longer lists the dismissed row.
  useEffect(() => {
    const move = moved.current;
    if (!move || proposals.some((note) => note.id === move.gone)) return;
    moved.current = undefined;
    (move.next ? dismissButtons.current.get(move.next) : heading.current)?.focus();
  });

  const h1 = (
    <Title order={1} ref={heading} tabIndex={-1}>
      Home
    </Title>
  );
  if (tasks.isError) {
    return (
      <Stack gap="md">
        {h1}
        <StatusAlert tone="critical" title="Home could not be loaded">
          Reload the page to try again.
        </StatusAlert>
      </Stack>
    );
  }
  if (!tasks.data || approvals.isPending || notifications.isPending) {
    return <Stack gap="md">{h1}</Stack>;
  }

  // A failed read is not an empty feed: its part shows the error instead of a setup prompt.
  const feedEmpty = approvals.isSuccess && notifications.isSuccess
    && pending.length === 0 && proposals.length === 0 && all.length === 0;
  if (feedEmpty) {
    // The chat page caches a provider or agent list it could not load as null under the same key.
    if (providers.isError || agents.isError || providers.data === null || agents.data === null) {
      return (
        <Stack gap="md">
          {h1}
          <StatusAlert tone="critical" title="Home could not be loaded">
            Reload the page to try again.
          </StatusAlert>
        </Stack>
      );
    }
    if (!providers.data || !agents.data) return <Stack gap="md">{h1}</Stack>;
    if (providers.data.length === 0) {
      return (
        <Section
          title="Home"
          emptyTitle="Connect a provider"
          emptyBody="Upmo needs a model to do the work. Connect a provider first."
          emptyAction={{ label: "Add provider", to: "/settings/providers/new" }}
        />
      );
    }
    if (pickableAgents(agents.data).length === 0) {
      return (
        <Section
          title="Home"
          emptyTitle="Add an agent"
          emptyBody="Upmo needs an agent before it can run tasks. Add one first."
          emptyAction={{ label: "Add an agent", to: "/agents" }}
        />
      );
    }
    return (
      <Section
        title="Home"
        emptyTitle="Your first task"
        emptyBody="Give Upmo a goal. It plans the work, does it and checks the result while you do something else."
        emptyAction={{ label: "Create task", to: "/tasks" }}
      />
    );
  }

  return (
    <Stack gap="lg">
      {h1}
      <NewTaskDialog opened={starting !== undefined} onClose={() => setStarting(undefined)} proposal={starting} />
      <ApprovalAnnouncer pending={approvals.data ? pending : undefined} />
      {approvals.isError ? (
        <Part title="Needs your approval">
          <ReadFailed message="Approvals could not be loaded." onRetry={() => void approvals.refetch()} />
        </Part>
      ) : pending.length > 0 ? (
        <Part title="Needs your approval">
          {pending.map((approval) => (
            <Stack key={approval.id} gap="xs">
              <ApprovalCard approval={approval} />
              <Link to="/tasks/$taskId" params={{ taskId: approval.taskId }}>
                Open task
              </Link>
            </Stack>
          ))}
        </Part>
      ) : null}
      {notifications.isError ? (
        <Part title="Proposed for you">
          <ReadFailed message="Proposals could not be loaded." onRetry={() => void notifications.refetch()} />
        </Part>
      ) : proposals.length > 0 ? (
        <Part title="Proposed for you">
          <Stack component="ul" gap="xs" m={0} p={0} style={{ listStyle: "none" }}>
            {proposals.map((note) => (
              <Group component="li" key={note.id} justify="space-between" gap="xs" wrap="wrap">
                <Text style={{ overflowWrap: "anywhere", minWidth: 0 }}>{note.title}</Text>
                <Group gap="xs">
                  <Button type="button" size="xs" onClick={() => setStarting({ id: note.id, title: note.title })}>
                    Start
                  </Button>
                  <Button
                    type="button"
                    size="xs"
                    variant="default"
                    ref={(button: HTMLButtonElement | null) => {
                      if (button) dismissButtons.current.set(note.id, button);
                      else dismissButtons.current.delete(note.id);
                    }}
                    onClick={() => dismiss.mutate(note.id)}
                  >
                    Dismiss
                  </Button>
                </Group>
              </Group>
            ))}
          </Stack>
        </Part>
      ) : null}
      {underway.length > 0 ? (
        <Part title="Underway">
          <ul className="task-list">
            {underway.map((task) => (
              <li key={task.id}>
                <TaskTile task={task} />
              </li>
            ))}
          </ul>
        </Part>
      ) : null}
      {recent.length > 0 ? (
        <Part title="Recent">
          <ul className="task-list">
            {recent.map((task) => (
              <li key={task.id}>
                <TaskTile task={task} />
              </li>
            ))}
          </ul>
        </Part>
      ) : null}
      {all.length > 0 ? (
        <Anchor component={Link} to="/tasks">
          All tasks
        </Anchor>
      ) : null}
    </Stack>
  );
}
