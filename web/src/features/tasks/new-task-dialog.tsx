import { Anchor, Group, Stack, Text } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useRef, useState, type FormEvent } from "react";
import { Button, Dialog, Input, Select, Textarea } from "@upmo-ai/components";

import {
  BrainError,
  NOTIFICATIONS_KEY,
  TASKS_KEY,
  agentsQueryKey,
  notificationsQueryKey,
  useApi,
  useWrite,
  type ApiClient,
} from "../../app/api";
import { pickableAgents } from "../chat/picks";
import { usdToMicro } from "../providers/models";
import { budgetProblem, goalMax, goalProblem } from "./rules";

const sandboxFailed = "the task sandbox could not start";
const proposalGone = "the proposal is gone";

/** A proposal the dialog starts from: its title is the first goal. */
export interface StartProposal {
  id: string;
  title: string;
}

function createProblem(error: Error) {
  if (error instanceof BrainError) {
    if (error.status === 409 && error.error === proposalGone) return "This proposal was already started or dismissed.";
    if (error.status === 400 && error.error === "agent not usable") {
      return "That agent cannot run tasks right now. Pick another.";
    }
    if (error.status === 503 && error.error === "the task needs a sandbox and none is configured") {
      return "This workspace has no sandbox configured for this task.";
    }
    if (error.status === 503 && error.error === sandboxFailed) return "The task sandbox could not start.";
    if (error.status === 503) return "The task runner is not available. Try again in a minute.";
    // withStepUp passes on a 403 after the confirmed retry.
    if (error.status === 403 && error.error === "sign in again") {
      return "A budget above 2.00 USD needs your passkey. The task was not created.";
    }
  }
  return error.message;
}

export function NewTaskDialog({ opened, onClose, proposal }: { opened: boolean; onClose: () => void; proposal?: StartProposal }) {
  if (!opened) return null;
  return (
    <Dialog opened onClose={onClose} title="New task" withCloseButton={false}>
      <NewTaskForm onClose={onClose} proposal={proposal} />
    </Dialog>
  );
}

function NewTaskForm({ onClose, proposal }: { onClose: () => void; proposal?: StartProposal }) {
  const api = useApi();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [goal, setGoal] = useState(proposal?.title ?? "");
  const [pickedAgentId, setPickedAgentId] = useState<string | null>(null);
  const [budget, setBudget] = useState("2.00");
  const [touched, setTouched] = useState(false);
  const [failure, setFailure] = useState("");
  const [failedTaskId, setFailedTaskId] = useState<string>();
  const openKey = useRef<{ input: string; key: string } | null>(null);

  const agentOptions = useQuery({
    queryKey: [...agentsQueryKey(), "new-task"],
    gcTime: 0,
    queryFn: async () => {
      const [agents, defaultId] = await Promise.all([api.agents.list(), api.defaultAgentId()]);
      return { agents: pickableAgents(agents), defaultId };
    },
  });
  const options = agentOptions.isError ? undefined : agentOptions.data;
  const agents = options?.agents ?? [];
  const agent = agents.find(({ id }) => id === pickedAgentId)
    ?? agents.find(({ id }) => id === options?.defaultId)
    ?? agents[0];

  const create = useWrite(
    (input: Parameters<ApiClient["createTask"]>) => api.createTask(...input),
    proposal ? [TASKS_KEY, NOTIFICATIONS_KEY] : [TASKS_KEY],
    {
      shown: true,
      done: "Task created.",
      onSuccess: async (created) => {
        onClose();
        await navigate({ to: "/tasks/$taskId", params: { taskId: created.id } });
      },
      onError: async (cause) => {
        setFailure(createProblem(cause));
        setFailedTaskId(cause instanceof BrainError && cause.status === 503 && cause.error === sandboxFailed ? cause.taskId : undefined);
        // The brain may have made the task before it refused (a 503 leaves it Failed), so the list is stale.
        await queryClient.invalidateQueries({ queryKey: TASKS_KEY });
        if (cause instanceof BrainError && cause.status === 409 && cause.error === proposalGone) {
          await queryClient.invalidateQueries({ queryKey: notificationsQueryKey() });
        }
      },
    },
  );

  const goalError = goalProblem(goal);
  const budgetError = budgetProblem(budget);
  const showGoalError = goalError !== null && (touched || goal.length > 0);

  const submit = (event: FormEvent) => {
    event.preventDefault();
    setTouched(true);
    if (goalError || budgetError || !agent || create.isPending) return;
    const amount = usdToMicro(budget);
    if (amount === null) return;
    setFailure("");
    const input = JSON.stringify([goal.trim(), agent.id, amount, proposal?.id ?? ""]);
    if (openKey.current?.input !== input) openKey.current = { input, key: crypto.randomUUID() };
    create.mutate([goal.trim(), undefined, {
      agentId: agent.id,
      budgetMicroUsd: amount,
      idempotencyKey: openKey.current.key,
      ...(proposal ? { proposalId: proposal.id } : {}),
    }]);
  };

  return (
    <form onSubmit={submit} noValidate>
      <Stack gap="md">
        <Textarea
          label="Goal"
          placeholder="What should Upmo get done?"
          description={`${goal.length} of ${goalMax} characters`}
          required
          data-autofocus
          minRows={3}
          value={goal}
          error={showGoalError ? goalError : undefined}
          onChange={(event) => {
            setGoal(event.currentTarget.value);
            setFailure("");
          }}
          onBlur={() => setTouched(true)}
        />
        {agentOptions.isError ? (
          <Group gap="xs">
            <Text role="alert" c="red" size="sm">Agents could not be loaded.</Text>
            <Button type="button" variant="default" size="xs" onClick={() => void agentOptions.refetch()}>
              Retry
            </Button>
          </Group>
        ) : agentOptions.isPending ? (
          <Text size="sm" c="dimmed">Checking for agents…</Text>
        ) : agent ? (
          <>
            <Select
              label="Agent"
              data={agents.map(({ id, name }) => ({ value: id, label: name }))}
              value={agent.id}
              allowDeselect={false}
              onChange={(id) => {
                setPickedAgentId(id);
                setFailure("");
              }}
            />
            <Input
              label="Budget (USD)"
              description="Above $2.00 you confirm with your passkey."
              inputMode="decimal"
              value={budget}
              error={budgetError ?? undefined}
              onChange={(event) => {
                setBudget(event.currentTarget.value);
                setFailure("");
              }}
            />
          </>
        ) : (
          <Text size="sm">
            <Anchor component={Link} to="/agents" onClick={onClose}>Add an agent</Anchor> to run tasks.
          </Text>
        )}
        {failure ? (
          <Text role="alert" c="red" size="sm">
            {failure}
          </Text>
        ) : null}
        {failure && failedTaskId ? (
          <Text size="sm">
            <Link to="/tasks/$taskId" params={{ taskId: failedTaskId }} onClick={onClose}>
              View failed task
            </Link>
          </Text>
        ) : null}
        <Group gap="xs">
          <Button type="submit" disabled={create.isPending || !agent || goalError !== null || budgetError !== null}>
            Create task
          </Button>
          <Button type="button" variant="default" onClick={onClose}>
            Cancel
          </Button>
        </Group>
      </Stack>
    </form>
  );
}
