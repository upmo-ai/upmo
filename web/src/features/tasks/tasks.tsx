import { Group, Stack, Text, Title } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import {
  Badge,
  BudgetCard,
  Button,
  ConfirmDialog,
  DeliveryCard,
  Dialog,
  EmptyState,
  EventStream,
  IconButton,
  Input,
  PageHeader,
  PhaseRail,
  SegmentedControl,
  StatusBadge,
  StatusDot,
  Tabs,
  TaskHeader,
  Textarea,
  ToolCallTrace,
  type EventItem,
} from "@upmo-ai/components";

import {
  BrainError,
  APPROVALS_KEY,
  TASKS_KEY,
  approvalsQueryKey,
  taskQueryKey,
  tasksQueryKey,
  useApi,
  useWrite,
  type Approval,
} from "../../app/api";
import { useLivePollMs } from "../../app/account-stream";
import { ArtifactsTab } from "../artifacts/artifacts";
import { MarkdownView } from "../artifacts/markdown-view";
import { ShareDialog } from "../identity/share-dialog";
import { usdToMicro } from "../providers/models";
import { CaretIcon, ShellIcon } from "../../ui/icons";
import { ApprovalAnnouncer, ApprovalCard, WaitingAnnouncer, WaitingCard } from "./approval-card";
import { taskControls } from "./controls";
import { NewTaskDialog } from "./new-task-dialog";
import { PlanSection } from "./plan-section";
import { preparingPollMs, streamingPollMs, workingPollMs } from "./preparing";
import { PreparingBlock } from "./preparing-block";
import { budgetProblem, messageMax, messageProblem, taskBudgetMax } from "./rules";
import { taskPhase, taskStatus } from "./status";
import { evictTask, useTaskStream } from "./stream";
import {
  failedResult,
  isTaskFilter,
  messageEventType,
  noResult,
  turnEventType,
  pendingResult,
  type Subtask,
  type Task,
  type TaskEvent,
  type TaskFilter,
} from "./types";

import "./tasks.css";

const filters: { label: string; value: TaskFilter }[] = [
  { label: "All", value: "All" },
  { label: "Underway", value: "Working" },
  { label: "Needs approval", value: "Needs approval" },
  { label: "Done", value: "Done" },
  { label: "Failed", value: "Failed" },
];

const ceilingSentence = "The budget cannot go above 1000.00 USD.";

const pauseSentences = {
  budget: "Paused: the budget is spent. Add funds to continue.",
  limit: "Paused: the monthly spend limit is reached. It resumes when the limit is raised or the month turns.",
  ended: "Ended by the owner. Resume to continue.",
};

function QueuedNotice() {
  return (
    <Group gap="xs">
      <Badge variant="light" size="sm">Queued</Badge>
      <Text size="sm" c="dimmed">Waiting for a free run slot.</Text>
    </Group>
  );
}

function AwaitingNotice() {
  return <Badge variant="light" size="sm">Waiting for subtasks</Badge>;
}

function taskCount(count: number) {
  return count === 1 ? "1 task" : `${count} tasks`;
}

export function pendingFor(approvals: Approval[] | undefined, taskId?: string) {
  return (approvals ?? []).filter(
    (item) => item.state === "pending" && (taskId === undefined || item.taskId === taskId),
  );
}

/** The spent share of the limit. pausePercent is the threshold, never this. */
function budgetPercent(task: Task) {
  if (!task.budgetMicroUsd || task.budgetMicroUsd <= 0) return 0;
  return Math.min(100, Math.round(((task.spentMicroUsd ?? 0) / task.budgetMicroUsd) * 100));
}

export function TasksPage() {
  const api = useApi();
  const [filter, setFilter] = useState<TaskFilter>("All");
  const [creating, setCreating] = useState(false);
  const livePollMs = useLivePollMs();
  const tasks = useQuery({
    queryKey: tasksQueryKey(),
    queryFn: () => api.listTasks(),
    refetchInterval: livePollMs,
    refetchOnWindowFocus: "always",
  });
  const approvals = useQuery({
    queryKey: approvalsQueryKey(),
    queryFn: () => api.approvals.list(),
    refetchInterval: livePollMs,
    refetchOnWindowFocus: "always",
  });
  const all = tasks.data ?? [];
  const visible = filter === "All" ? all : all.filter((task) => task.status === filter);
  const pending = pendingFor(approvals.data);

  return (
    <Stack gap="md" className="task-screen">
      <PageHeader
        title="Tasks"
        actions={
          all.length > 0 ? (
            <Button type="button" onClick={() => setCreating(true)}>
              New task
            </Button>
          ) : undefined
        }
      />
      <NewTaskDialog opened={creating} onClose={() => setCreating(false)} />
      {tasks.isError ? (
        <Text role="alert" c="red">
          {tasks.error?.message ?? "Failed to load tasks."}
        </Text>
      ) : null}
      {approvals.isError ? (
        <Text role="alert" c="red">
          {approvals.error?.message ?? "Failed to load approvals."}
        </Text>
      ) : null}
      <ApprovalAnnouncer pending={approvals.data ? pending : undefined} />
      {pending.map((approval) => (
        <ApprovalCard key={approval.id} approval={approval} />
      ))}
      <Group justify="space-between" align="center" wrap="wrap">
        <SegmentedControl
          data-testid="task-filter"
          className="task-filter"
          value={filter}
          onChange={(value) => {
            if (isTaskFilter(value)) setFilter(value);
          }}
          data={filters}
        />
        {tasks.data ? <Text data-testid="task-count">{taskCount(visible.length)}</Text> : null}
      </Group>
      {tasks.data && all.length === 0 ? (
        <EmptyState
          title="Your first task"
          description="Give Upmo a goal. It plans the work, does it and checks the result while you do something else."
          icon={<CaretIcon size={24} />}
          action={
            <Button type="button" onClick={() => setCreating(true)}>
              New task
            </Button>
          }
          firstRun
        />
      ) : null}
      {tasks.data && all.length > 0 ? (
        <ul className="task-list" aria-label="Tasks">
          {visible.map((task) => (
            <li key={task.id}>
              <TaskTile task={task} />
            </li>
          ))}
        </ul>
      ) : null}
    </Stack>
  );
}

/** One task in a list: its title, status and figures, linking to the task. */
export function TaskTile({ task }: { task: Task }) {
  return (
    <Link to="/tasks/$taskId" params={{ taskId: task.id }} className="task-tile">
      <div className="task-tile-head">
        <span className="task-tile-title">{task.title}</span>
        <StatusBadge
          className="task-tile-badge"
          status={taskStatus(task, task.runner_owned === true && task.pause_reason != null)}
          data-testid="task-status"
        />
      </div>
      {task.status === "Working" && task.run_state === "queued" ? <QueuedNotice /> : null}
      {task.run_state === "awaiting" ? <AwaitingNotice /> : null}
      <TileMeta task={task} />
    </Link>
  );
}

/** The figures a task has reported. A figure it has not reported is left out. */
function TileMeta({ task }: { task: Task }) {
  const facts: ReactNode[] = [];
  if (task.cost) {
    facts.push(
      <span key="cost" className="task-tile-cost">
        {task.cost}
      </span>,
    );
  }
  if (task.tokens) facts.push(<span key="tokens">{Math.round(task.tokens / 1000)}k tokens</span>);
  if (task.model) facts.push(<span key="model">{task.model}</span>);
  if (facts.length === 0) return null;
  return (
    <div className="task-tile-meta">
      {facts.flatMap((fact, index) =>
        index === 0 ? [fact] : [<span key={`dot-${index}`}>·</span>, fact],
      )}
    </div>
  );
}

function isMessage(event: TaskEvent) {
  return event.type === messageEventType;
}

function isTurn(event: TaskEvent) {
  return event.type === turnEventType;
}

function eventMessage(ev: TaskEvent) {
  if (isMessage(ev)) return `${ev.fromParent ? "From the parent task" : "You"}: ${ev.message}`;
  return isTurn(ev) ? `Agent: ${ev.message}` : ev.message;
}

function streamEvents(events: TaskEvent[], live: boolean): EventItem[] {
  // Messages from people are not progress, so the live marker skips them.
  let liveIndex = -1;
  events.forEach((ev, index) => {
    if (!isMessage(ev)) liveIndex = index;
  });
  return events.map((ev, index) => ({
    id: ev.id,
    time: ev.time,
    status: ev.phase,
    message: eventMessage(ev),
    detail:
      ev.detail || ev.tools
        ? [
            ...(ev.detail ?? []),
            ...(ev.tools ?? []).map((tool) => (
              <ToolCallTrace
                key={tool.id}
                name={tool.name}
                status={tool.status}
                args={tool.args}
                result={tool.result}
                error={tool.error}
                duration={tool.duration}
              />
            )),
          ]
        : undefined,
    live: live && index === liveIndex,
  }));
}

function FundTaskDialog({ task, onClose }: { task: Task; onClose: () => void }) {
  const api = useApi();
  const [amount, setAmount] = useState("2.00");
  const fund = useWrite(
    (add: number) => api.fundTask(task.id, add),
    [TASKS_KEY],
    { shown: true, done: "Funds added.", onSuccess: onClose },
  );
  const addition = usdToMicro(amount);
  const current = task.budgetMicroUsd;
  const total = addition === null || current === undefined ? null : current + addition;
  const problem = budgetProblem(amount)
    ?? (current === undefined ? "The current budget is unavailable." : null)
    ?? (total !== null && total > taskBudgetMax ? ceilingSentence : null);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!problem && addition !== null && !fund.isPending) fund.mutate(addition);
  };

  return (
    <Dialog opened title="Fund task" onClose={() => { if (!fund.isPending) onClose(); }} withCloseButton={false}>
      <form onSubmit={submit} noValidate>
        <Stack gap="md">
          <Input
            label="Amount to add (USD)"
            inputMode="decimal"
            data-autofocus
            value={amount}
            error={problem ?? undefined}
            onChange={(event) => {
              setAmount(event.currentTarget.value);
              if (fund.isError) fund.reset();
            }}
          />
          {fund.isError ? (
            // A 400 means the sum is over the cap: someone may have funded since this page read the budget.
            <Text role="alert" c="red" size="sm">
              {fund.error instanceof BrainError && fund.error.status === 400 ? ceilingSentence : fund.error.message}
            </Text>
          ) : null}
          <Group justify="flex-end">
            <Button type="button" variant="default" disabled={fund.isPending} onClick={onClose}>Cancel</Button>
            <Button type="submit" loading={fund.isPending} disabled={problem !== null}>Add funds</Button>
          </Group>
        </Stack>
      </form>
    </Dialog>
  );
}

export function TaskPage() {
  const params = useParams({ strict: false });
  const taskId = typeof params.taskId === "string" ? params.taskId : "";
  const api = useApi();
  const [shareOpen, setShareOpen] = useState(false);
  const [failTaskId, setFailTaskId] = useState<string | null>(null);
  const [endTaskId, setEndTaskId] = useState<string | null>(null);
  const [fundTaskId, setFundTaskId] = useState<string | null>(null);
  const [activityView, setActivityView] = useState<"summary" | "events">("summary");
  const [following, setFollowing] = useState(true);
  const [taskMessage, setTaskMessage] = useState("");
  // The tab the person picked, for this task only; a new task starts on its default tab.
  const [picked, setPicked] = useState<{ taskId: string; tab: string | null }>();

  // The stream carries status and events, so while it is open a working task
  // is read only now and then for the rest; otherwise it is polled as before.
  // The hook sits before the query because the refetchInterval callback
  // already runs during the first render.
  const { state: stream, live: liveText } = useTaskStream(taskId);
  const livePollMs = useLivePollMs();
  const queryClient = useQueryClient();
  // A 403 or 404 on this task: its cached data is dropped and not read again.
  const [refused, setRefused] = useState<{ taskId: string; status: number }>();
  const refusedStatus = refused?.taskId === taskId ? refused.status : undefined;
  const detail = useQuery({
    queryKey: taskQueryKey(taskId),
    queryFn: async () => {
      try {
        return await api.getTask(taskId);
      } catch (error) {
        if (error instanceof BrainError && (error.status === 403 || error.status === 404)) {
          setRefused({ taskId, status: error.status });
        }
        throw error;
      }
    },
    enabled: stream !== "lost" && refusedStatus === undefined,
    refetchInterval: (query) => {
      const data = query.state.data ? [query.state.data] : undefined;
      if (stream === "streaming") return streamingPollMs(data, taskId);
      return preparingPollMs(data, taskId) || workingPollMs(data, taskId);
    },
  });
  const approvals = useQuery({
    queryKey: approvalsQueryKey(),
    queryFn: () => api.approvals.list(),
    refetchInterval: livePollMs,
    refetchOnWindowFocus: "always",
  });
  const fail = useWrite((id: string) => api.failTask(id), [TASKS_KEY, APPROVALS_KEY], {
    shown: true,
    done: "Task marked failed.",
    onSuccess: () => setFailTaskId(null),
  });
  const end = useWrite(() => api.endTask(taskId), [TASKS_KEY], {
    shown: true,
    done: "Task ended.",
    onSuccess: () => setEndTaskId(null),
  });
  const steer = useWrite(() => api.resumeTask(taskId), [TASKS_KEY], { done: "Task resumed." });
  // The draft is cleared when the message is sent, so anything typed while the post is in
  // flight is a new draft. A failed post puts the unsent text back in front of it.
  const post = useWrite((body: string) => api.postTaskMessage(taskId, body), [TASKS_KEY], {
    shown: true,
    onError: (_error, body) => setTaskMessage((draft) => (draft === "" ? body : `${body}\n${draft}`)),
  });

  useEffect(() => {
    if (refusedStatus !== undefined) void evictTask(queryClient, taskId);
  }, [refusedStatus, queryClient, taskId]);

  const task = detail.data;
  const pending = pendingFor(approvals.data, taskId);

  const gone = stream === "lost" ? 403 : refusedStatus;
  if (gone !== undefined) {
    return <Text>{gone === 404 ? "This task is not in the workspace." : "You no longer have access to this task."}</Text>;
  }
  if (!task && detail.isError) {
    return (
      <Text role="alert" c="red">
        {detail.error.message || "Failed to load the task."}
      </Text>
    );
  }
  if (!task || approvals.isPending) return null;

  const phase = taskPhase(task);
  const pauseReason = task.runner_owned && task.status === "Working" ? task.pause_reason : null;
  const isPaused = pauseReason != null;
  const status = taskStatus(task, isPaused);
  const tab = picked?.taskId === taskId ? picked.tab : task.status === "Done" ? "result" : "activity";
  // Fail closed: approvals that could not be read may hold one, so steer as if one is pending.
  const hasPendingApproval = approvals.data === undefined || pending.length > 0;
  const controls = taskControls(task, hasPendingApproval);
  // fund is owner and open. A verifying task refuses an accept; a review_limit hold also shows phase Verifying but takes one.
  const canAccept = controls.fund && !(task.status === "Working" && task.phase === "Verifying");
  // A viewer who is not the owner learns only why the task waits, and never decides.
  const waitingReason = task.can_control === true ? null : (task.waiting_reason ?? null);
  const live = task.status === "Working" && !isPaused;
  const steering = steer.isPending || end.isPending;
  const failing = openSubtasks(task.subtasks);
  const events = task.events ?? [];
  const messages = events.filter(isMessage);
  const agentText = liveText ?? events.filter(isTurn).at(-1)?.message;
  const messageTooLong = taskMessage.length > messageMax;
  const send = () => {
    if (post.isPending || messageProblem(taskMessage) !== null) return;
    post.mutate(taskMessage.trim());
    setTaskMessage("");
  };

  const budget =
    task.cost !== undefined &&
    task.spendLimit !== undefined &&
    task.budgetMicroUsd !== undefined &&
    task.pausePercent !== undefined
      ? {
          percent: budgetPercent(task),
          cost: task.cost,
          limit: task.spendLimit,
          pauseAt: task.pausePercent,
        }
      : null;

  return (
    <Stack gap="md" className="task-screen task-detail-page">
      <ApprovalAnnouncer pending={approvals.data ? pending : undefined} />
      <WaitingAnnouncer reason={waitingReason} />
      {approvals.isError ? (
        <Group gap="xs">
          <Text role="alert" c="red">Approvals could not be loaded.</Text>
          <Button variant="default" size="xs" onClick={() => void approvals.refetch()}>Retry</Button>
        </Group>
      ) : null}
      {waitingReason !== null ? (
        <WaitingCard reason={waitingReason} />
      ) : (
        pending.map((approval) => <ApprovalCard key={approval.id} approval={approval} />)
      )}

      <TaskHeader
        className="task-header"
        title={task.title}
        status={status}
        meta={{
          runNumber: task.runNumber,
          engine: task.engine,
          model: task.model,
          startedAt: task.startedAt,
          cost: task.cost,
        }}
        detail={task.detail?.trim().toLowerCase() === status.toLowerCase() ? undefined : task.detail}
        paused={isPaused}
        onShare={() => setShareOpen(true)}
      />

      {task.status === "Working" && task.run_state === "queued" ? <QueuedNotice /> : null}
      {task.run_state === "awaiting" ? <AwaitingNotice /> : null}
      {pauseReason ? <Text size="sm" c="dimmed">{pauseSentences[pauseReason]}</Text> : null}

      {controls.fail ? (
        <Group justify="flex-end">
          <Button variant="default" disabled={fail.isPending} onClick={() => {
            fail.reset();
            setFailTaskId(taskId);
          }}>
            Fail
          </Button>
          <ConfirmDialog
            opened={failTaskId === taskId}
            title="Fail this task?"
            body="It stops for good and cannot be resumed."
            action="Fail task"
            destructive
            busy={fail.isPending}
            onClose={() => setFailTaskId(null)}
            onConfirm={() => fail.mutate(taskId)}
          >
            {fail.isError ? <Text role="alert" c="red" size="sm">{fail.error.message}</Text> : null}
          </ConfirmDialog>
        </Group>
      ) : null}

      <ShareDialog opened={shareOpen} task={task} onClose={() => setShareOpen(false)} />

      <div className="u-task-layout">
        <div className="task-main-col">
          <PreparingBlock task={task} />
          <Tabs value={tab} onChange={(value) => setPicked({ taskId, tab: value })}>
            <Tabs.List>
              <Tabs.Tab value="activity">Activity</Tabs.Tab>
              <Tabs.Tab value="result">Result</Tabs.Tab>
              <Tabs.Tab value="artifacts">Artifacts</Tabs.Tab>
            </Tabs.List>

            <Tabs.Panel value="activity" pt="md">
              <SegmentedControl
                size="xs"
                aria-label="Activity view"
                value={activityView}
                onChange={(val) => setActivityView(val as "summary" | "events")}
                data={[
                  { label: "Summary", value: "summary" },
                  { label: "All events", value: "events" },
                ]}
                className="task-activity-seg"
              />

              {activityView === "summary" ? (
                <div className="task-summary-view">
                  <PhaseRail
                    className="task-phases"
                    current={phase === "Done" ? null : task.phase}
                    done={phase === "Done"}
                    failed={phase === "Failed"}
                  />

                  <PlanSection task={task} canAccept={canAccept} />

                  {agentText !== undefined ? (
                    <Stack gap="xs" mt="md">
                      <Title order={2}>Agent</Title>
                      {/* Plain text only. Busy while live, never aria-live, so a screen reader is not read every half second. */}
                      <Text
                        className="task-agent-text"
                        data-testid="task-agent"
                        aria-busy={liveText !== undefined || undefined}
                      >
                        {agentText}
                      </Text>
                    </Stack>
                  ) : null}

                  {task.subtasks && task.subtasks.length > 0 ? (
                    <Stack gap="xs" mt="md">
                      <Title order={2}>Subtasks</Title>
                      <SubtaskList nodes={task.subtasks} label="Subtasks" />
                    </Stack>
                  ) : null}

                  {messages.length > 0 ? (
                    <Stack gap="xs" mt="md">
                      <Title order={2}>Messages</Title>
                      <ul className="task-messages" aria-label="Messages">
                        {messages.map((message) => (
                          <li key={message.id} className="task-message">
                            <time className="task-message-time">{message.time}</time>
                            {message.fromParent ? <span className="task-message-from">From the parent task</span> : null}
                            <span className="task-message-body">{message.message}</span>
                          </li>
                        ))}
                      </ul>
                    </Stack>
                  ) : null}

                  {controls.composer ? (
                    <div className="task-composer">
                      <Textarea
                        minRows={2}
                        placeholder="Message this task…"
                        aria-label="Message this task"
                        aria-invalid={messageTooLong}
                        value={taskMessage}
                        onChange={(e) => {
                          setTaskMessage(e.currentTarget.value);
                          if (post.isError) post.reset();
                        }}
                        onKeyDown={(e) => {
                          // Enter confirms an IME candidate; it must not send the message.
                          if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
                            e.preventDefault();
                            send();
                          }
                        }}
                      />
                      <div className="task-composer-foot">
                        <Text size="xs" c="dimmed">
                          Upmo reads it at the next step and replies here.
                        </Text>
                        <IconButton
                          size="sm"
                          variant="filled"
                          aria-label="Send message"
                          disabled={messageProblem(taskMessage) !== null || post.isPending}
                          onClick={send}
                        >
                          <ShellIcon concept="action.send" size={16} />
                        </IconButton>
                      </div>
                      {messageTooLong ? (
                        <Text size="xs" c="red" role="alert">
                          {messageProblem(taskMessage)}
                        </Text>
                      ) : null}
                      {post.isError ? (
                        <Text size="xs" c="red" role="alert">
                          {post.error.message}
                        </Text>
                      ) : null}
                    </div>
                  ) : controls.note ? (
                    <Text size="sm" c="dimmed">{controls.note}</Text>
                  ) : null}
                </div>
              ) : (
                events.length > 0 ? (
                  <EventStream
                    className="task-events"
                    events={streamEvents(events, live)}
                    following={following}
                    onFollowChange={setFollowing}
                  />
                ) : (
                  <Text className="task-events" c="dimmed">
                    No events yet.
                  </Text>
                )
              )}
            </Tabs.Panel>

            <Tabs.Panel value="result" pt="md">
              <Stack gap="lg">
                <section>
                  <Title order={2} className="task-section-heading">
                    Summary
                  </Title>
                  <div className="u-card task-result-card">
                    <div data-testid="task-result">
                      {task.status === "Done" && task.result ? (
                        <MarkdownView source={task.result} />
                      ) : (
                        <Text>
                          {task.status === "Done" ? noResult : task.status === "Failed" ? failedResult : pendingResult}
                        </Text>
                      )}
                    </div>
                  </div>
                </section>
              </Stack>
            </Tabs.Panel>

            <Tabs.Panel value="artifacts" pt="md">
              <ArtifactsTab key={taskId} taskId={taskId} active={tab === "artifacts"} />
            </Tabs.Panel>
          </Tabs>
        </div>

        <aside className="u-task-side">
          {budget ? (
            <BudgetCard
              percent={budget.percent}
              cost={budget.cost}
              limit={budget.limit}
              tokens={task.tokens}
              pauseAt={budget.pauseAt}
              // A full page load is expected until the design system offers a router-aware link.
              usageHref="/usage"
            />
          ) : (
            <div className="u-card task-side-card">
              <h4 className="task-side-card-title">Budget</h4>
              <Text size="sm">Spent: {task.cost ?? "Unknown"}</Text>
              <Text size="sm">Limit: {task.spendLimit ?? "Unknown"}</Text>
            </div>
          )}

          {controls.fund || controls.end || controls.resume ? (
            <Group gap="xs">
              {controls.fund ? (
                <Button variant="default" disabled={steering} onClick={() => setFundTaskId(taskId)}>Fund</Button>
              ) : null}
              {controls.end ? (
                <Button variant="default" disabled={steering} onClick={() => {
                  end.reset();
                  setEndTaskId(taskId);
                }}>End</Button>
              ) : null}
              {controls.resume ? (
                <Button variant="default" disabled={steering} onClick={() => steer.mutate()}>Resume</Button>
              ) : null}
            </Group>
          ) : null}
          {controls.end ? (
            <ConfirmDialog
              opened={endTaskId === taskId}
              title="Stop this run?"
              body={failing === 0
                ? "You can resume this run later."
                : `It permanently fails ${failing === 1 ? "1 open subtask" : `${failing} open subtasks`}. You can resume this run later.`}
              action="Stop run"
              busy={end.isPending}
              onClose={() => setEndTaskId(null)}
              onConfirm={() => end.mutate()}
            >
              {end.isError ? <Text role="alert" c="red" size="sm">{end.error.message}</Text> : null}
            </ConfirmDialog>
          ) : null}
          {controls.fund && fundTaskId === taskId ? (
            <FundTaskDialog
              key={taskId}
              task={task}
              onClose={() => setFundTaskId((open) => open === taskId ? null : open)}
            />
          ) : null}
          {task.runner_owned && task.can_control !== true ? (
            <Text size="sm" c="dimmed">Only the owner can fund, resume or end this task.</Text>
          ) : null}

          {task.deliveryChannel ? (
            <DeliveryCard channel={task.deliveryChannel} when={task.deliveryWhen ?? "Unknown"} />
          ) : null}

          {task.sources && task.sources.length > 0 ? (
            <div className="u-card task-side-card">
              <h4 className="task-side-card-title">Sources</h4>
              <div className="task-sources-chips">
                {task.sources.map((src) => (
                  <span key={src} className="u-chip task-source-chip">
                    {src}
                  </span>
                ))}
              </div>
            </div>
          ) : null}

          {task.runHistory && task.runHistory.length > 0 ? (
            <div className="u-card task-side-card">
              <h4 className="task-side-card-title">Run history</h4>
              <ul className="task-run-history-list" aria-label="Run history">
                {task.runHistory.map((item) => (
                  <li key={item.run} className="task-run-history-item">
                    <span>Run {item.run}</span>
                    <span className="task-run-history-status">
                      <StatusDot status={item.status} label={`Run ${item.run}: ${item.status}`} />
                      <span aria-hidden="true">{item.status}</span>
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
        </aside>
      </div>
    </Stack>
  );
}

/** Subtasks at any depth that are not Done or Failed: ending the parent fails them for good. */
function openSubtasks(nodes: Subtask[] = []): number {
  return nodes.reduce(
    (count, node) => count + (node.status !== "Done" && node.status !== "Failed" ? 1 : 0) + openSubtasks(node.children),
    0,
  );
}

function SubtaskList({ nodes, label }: { nodes: Subtask[]; label?: string }) {
  return (
    <ul className="subtask-tree" aria-label={label}>
      {nodes.map((node) => (
        <li key={node.id}>
          <span className="subtask-row">
            <span>{node.title}</span>
            <StatusBadge status={node.status} data-testid="subtask-status" />
          </span>
          {node.children && node.children.length > 0 ? <SubtaskList nodes={node.children} /> : null}
        </li>
      ))}
    </ul>
  );
}
