import { Anchor, Group, Stack, Text } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState, type FormEvent } from "react";
import { Button, Dialog, Input, Select, Switch, Textarea } from "@upmo-ai/components";

import { BrainError, TASKS_KEY, agentsQueryKey, useApi, useWrite, type ApiClient } from "../../app/api";
import { pickableAgents } from "../chat/picks";
import { usdToMicro } from "../providers/models";
import { budgetProblem, goalMax, goalProblem, repoProblem } from "./rules";

const sandboxMissing =
  "This task needs a sandbox and none is set up yet. Ask an admin to configure one, then try again.";

function createProblem(error: Error, auto: boolean) {
  if (error instanceof BrainError) {
    if (error.status === 400 && error.error === "agent not usable") {
      return "That agent cannot run tasks right now. Pick another.";
    }
    if (error.status === 503) {
      return auto ? "The task runner is not available. Try again in a minute." : sandboxMissing;
    }
    // withStepUp rethrows the original 403 when the person cancels the passkey prompt.
    if (error.status === 403 && error.error === "sign in again") {
      return "A budget above 2.00 USD needs your passkey. The task was not created.";
    }
  }
  return error.message;
}

export function NewTaskDialog({ opened, onClose }: { opened: boolean; onClose: () => void }) {
  if (!opened) return null;
  return (
    <Dialog opened onClose={onClose} title="New task" withCloseButton={false}>
      <NewTaskForm onClose={onClose} />
    </Dialog>
  );
}

function NewTaskForm({ onClose }: { onClose: () => void }) {
  const api = useApi();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [goal, setGoal] = useState("");
  const [repo, setRepo] = useState("");
  const [autoRequested, setAutoRequested] = useState(true);
  const [pickedAgentId, setPickedAgentId] = useState<string | null>(null);
  const [budget, setBudget] = useState("2.00");
  const [touched, setTouched] = useState(false);
  const [advanced, setAdvanced] = useState(false);
  const [failure, setFailure] = useState("");
  const [repoFocus, setRepoFocus] = useState(0);
  const advancedRef = useRef<HTMLDivElement>(null);
  const openKey = useRef<{ input: string; key: string } | null>(null);

  const agentOptions = useQuery({
    queryKey: [...agentsQueryKey(), "new-task"],
    gcTime: 0,
    retry: false,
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
  const hasRepo = repo !== "";
  const auto = autoRequested && !hasRepo && agent !== undefined;

  // An invalid repository opens Advanced, so move focus to the field that needs fixing.
  useEffect(() => {
    if (repoFocus > 0) advancedRef.current?.querySelector("input")?.focus();
  }, [repoFocus]);

  const create = useWrite(
    (input: Parameters<ApiClient["createTask"]>) => api.createTask(...input),
    [TASKS_KEY],
    {
      shown: true,
      onSuccess: async (created) => {
        onClose();
        await navigate({ to: "/tasks/$taskId", params: { taskId: created.id } });
      },
      onError: async (cause, input) => {
        setFailure(createProblem(cause, input[2] !== undefined));
        // The brain may have made the task before it refused (a 503 leaves it Failed), so the list is stale.
        await queryClient.invalidateQueries({ queryKey: TASKS_KEY });
      },
    },
  );

  const goalError = goalProblem(goal);
  const repoError = repoProblem(repo);
  const budgetError = auto ? budgetProblem(budget) : null;
  const checkingAgents = autoRequested && agentOptions.isPending;
  const showGoalError = goalError !== null && (touched || goal.length > 0);

  const submit = (event: FormEvent) => {
    event.preventDefault();
    setTouched(true);
    if (goalError || budgetError || checkingAgents || create.isPending) return;
    if (repoError) {
      setAdvanced(true);
      setRepoFocus((count) => count + 1);
      return;
    }
    setFailure("");
    if (auto) {
      const amount = usdToMicro(budget);
      if (amount === null) return;
      const input = JSON.stringify([goal.trim(), agent.id, amount]);
      if (openKey.current?.input !== input) openKey.current = { input, key: crypto.randomUUID() };
      create.mutate([goal.trim(), undefined, { agentId: agent.id, budgetMicroUsd: amount, idempotencyKey: openKey.current.key }]);
    } else {
      create.mutate([goal.trim(), repo.trim() || undefined]);
    }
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
        <Switch
          label="Auto run"
          description={hasRepo ? "Auto run cannot use a repository yet."
            : checkingAgents ? "Checking for agents…"
            : agents.length === 0 ? (
              <>
                <Anchor component={Link} to="/agents" onClick={onClose}>Add an agent</Anchor> to use Auto run.
              </>
            )
            : "Upmo plans and works on its own, within the budget."}
          checked={auto}
          disabled={hasRepo || agents.length === 0}
          onChange={(event) => {
            setAutoRequested(event.currentTarget.checked);
            setFailure("");
          }}
        />
        {auto ? (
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
        ) : null}
        <div>
          <Button
            type="button"
            variant="subtle"
            aria-expanded={advanced}
            aria-controls="new-task-advanced"
            onClick={() => setAdvanced(!advanced)}
          >
            Advanced
          </Button>
        </div>
        {advanced ? (
          <div id="new-task-advanced" ref={advancedRef}>
            <Input
              label="Repository"
              description="Optional. Use owner/name or an https URL."
              placeholder="upmo-ai/upmo"
              value={repo}
              error={repo.trim() !== "" ? repoError : undefined}
              onChange={(event) => {
                const value = event.currentTarget.value;
                setRepo(value);
                if (value !== "") setAutoRequested(false);
                setFailure("");
              }}
            />
          </div>
        ) : null}
        {failure ? (
          <Text role="alert" c="red" size="sm">
            {failure}
          </Text>
        ) : null}
        <Group gap="xs">
          <Button type="submit" disabled={create.isPending || checkingAgents || goalError !== null || budgetError !== null}>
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
