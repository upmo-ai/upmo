import { Card, Checkbox, Group, Radio, SimpleGrid, Stack, Text, ThemeIcon, Title } from "@mantine/core";
import { IconPlus, IconRobot, IconSearch } from "@tabler/icons-react";
import { useQuery } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";
import { Badge, Button, ConfirmDialog, Dialog, Input, Select, StatusAlert, Switch, Textarea } from "@upmo-ai/components";

import {
  AGENTS_KEY,
  agentsQueryKey,
  connectorsQueryKey,
  gatewayRoutesQueryKey,
  knowledgeFoldersQueryKey,
  PROVIDERS_KEY,
  providersQueryKey,
  teamsQueryKey,
  useApi,
  useWrite,
  type AgentInput,
  type AgentProfile,
  type PlanApproval,
} from "../../app/api";
import { chatRoutes } from "../chat/picks";
import { KNOWN_CONNECTORS, liveGrants } from "../connectors/connectors";
import { memberAgentsOffCopy, useMemberSwitchOff } from "../models/member-routes";
import { fetchCanShare, sharedNote } from "../providers/sharing";
import {
  agentProblem,
  checkCriteriaProblem,
  choiceOf,
  choiceValue,
  descriptionProblem,
  draftOf,
  draftProblem,
  emptyDraft,
  foldersProblem,
  listProblem,
  modelChoices,
  nameMax,
  nameProblem,
  overlayMax,
  overlayProblem,
  routeProblem,
  savePatch,
  trimmedDraft,
  type AgentDraft,
  type ShareAsk,
} from "./rules";

import "./agents.css";

function matches(agent: AgentProfile, search: string): boolean {
  const q = search.toLowerCase().trim();
  if (q === "") return true;
  return [agent.name, agent.description, agent.route, agent.model_provider, agent.model_id].some((field) =>
    field.toLowerCase().includes(q),
  );
}

export function AgentsPage() {
  const api = useApi();

  // The list is read from the shared client on every mount, never seeded with a
  // snapshot, as the providers page does.
  const agentsQuery = useQuery({ queryKey: agentsQueryKey(), queryFn: () => api.agents.list() });
  const agents = agentsQuery.data ?? [];
  // Own agents stay listed while the switch is off; the brain answers can_manage false on them.
  const agentsOff = useMemberSwitchOff("allow_member_agents");

  const [search, setSearch] = useState("");
  // null: no dialog; "new": the create dialog; an agent: its edit dialog.
  const [editing, setEditing] = useState<AgentProfile | "new" | null>(null);
  const [removing, setRemoving] = useState<AgentProfile | null>(null);
  const [removeError, setRemoveError] = useState("");

  const remove = useWrite((id: string) => api.agents.remove(id), [AGENTS_KEY], {
    shown: true,
    done: "Agent deleted.",
    onSuccess: () => setRemoving(null),
    onError: (cause) => setRemoveError(agentProblem(cause)),
  });

  const askRemove = (agent: AgentProfile | null) => {
    setRemoveError("");
    setRemoving(agent);
  };

  const shown = agents.filter((agent) => matches(agent, search));

  return (
    <Stack gap="lg" className="identity-page">
      <Group justify="space-between" align="center" wrap="wrap" gap="md">
        <Stack gap={4}>
          <Title order={1}>Agents</Title>
          <Text c="dimmed" size="sm">
            An agent is a saved profile you pick for chat and tasks: instructions, route, model, tools, and checks.
          </Text>
          {agentsOff ? <StatusAlert tone="attention">{memberAgentsOffCopy}</StatusAlert> : null}
        </Stack>
        <Group gap="sm" wrap="wrap">
          {agents.length > 0 && (
            <Input
              placeholder="Search agents..."
              aria-label="Search agents"
              leftSection={<IconSearch size={16} aria-hidden="true" />}
              size="sm"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              style={{ width: 220 }}
            />
          )}
          {agentsOff ? null : (
            <Button leftSection={<IconPlus size={16} aria-hidden="true" />} onClick={() => setEditing("new")}>
              New agent
            </Button>
          )}
        </Group>
      </Group>

      {agentsQuery.isPending ? (
        <Text c="dimmed" size="sm" role="status">
          Loading agents
        </Text>
      ) : agentsQuery.isError ? (
        <StatusAlert tone="critical" title="Agents could not be loaded">
          {agentProblem(agentsQuery.error)}
        </StatusAlert>
      ) : agents.length === 0 ? (
        <Card withBorder radius="lg" padding="xl" style={{ borderStyle: "dashed" }}>
          <Stack align="center" gap="sm" py={48}>
            <ThemeIcon variant="light" size={48} radius="lg" color="teal">
              <IconRobot size={24} aria-hidden="true" />
            </ThemeIcon>
            <Title order={3}>Add an agent</Title>
            <Text c="dimmed" size="sm" maw={360} ta="center">
              Give a way of working a name, then pick it when you start a chat or a task.
            </Text>
            {agentsOff ? null : (
              <Button mt="xs" leftSection={<IconPlus size={16} aria-hidden="true" />} onClick={() => setEditing("new")}>
                New agent
              </Button>
            )}
          </Stack>
        </Card>
      ) : shown.length === 0 ? (
        <Card withBorder radius="lg" padding="xl">
          <Text c="dimmed" ta="center">
            No agents found matching &ldquo;{search}&rdquo;.
          </Text>
        </Card>
      ) : (
        <SimpleGrid cols={{ base: 1, sm: 2, lg: 3 }} spacing="md">
          {shown.map((agent) => (
            <AgentCard
              key={agent.id}
              agent={agent}
              onEdit={() => setEditing(agent)}
              onDelete={() => askRemove(agent)}
            />
          ))}
        </SimpleGrid>
      )}

      {editing ? (
        <AgentDialog agent={editing === "new" ? undefined : editing} onClose={() => setEditing(null)} />
      ) : null}

      <ConfirmDialog
        opened={Boolean(removing)}
        title={removing ? `Delete ${removing.name}` : "Delete agent"}
        body="Chats that used this agent keep their replies. A reply asked for with it again will fail."
        action="Delete agent"
        destructive
        busy={remove.isPending}
        onClose={() => askRemove(null)}
        onConfirm={() => {
          if (removing) remove.mutate(removing.id);
        }}
      >
        {removeError ? (
          <StatusAlert tone="critical" title="Could not delete">
            {removeError}
          </StatusAlert>
        ) : null}
      </ConfirmDialog>
    </Stack>
  );
}

function AgentCard({
  agent,
  onEdit,
  onDelete,
}: {
  agent: AgentProfile;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const note = sharedNote(agent);
  const model = agent.model_id ? `${agent.model_provider} / ${agent.model_id}` : "";
  return (
    <Card withBorder radius="lg" padding="md" data-testid={`agent-card-${agent.id}`}>
      <Stack gap="xs" h="100%">
        <Group justify="space-between" align="flex-start" wrap="nowrap" gap="xs">
          <Title order={3} size="h4">
            {agent.name}
          </Title>
          <Group gap={4} wrap="nowrap">
            {note ? (
              <Badge variant="light" size="sm">
                {note.badge}
              </Badge>
            ) : null}
            {agent.enabled ? null : (
              <Badge variant="light" size="sm">
                Off
              </Badge>
            )}
            {agent.enabled && !agent.usable ? (
              <Badge variant="light" size="sm">
                Inactive
              </Badge>
            ) : null}
          </Group>
        </Group>
        {agent.description ? (
          <Text size="sm" c="dimmed">
            {agent.description}
          </Text>
        ) : null}
        {agent.route ? <Text size="xs">Route: {agent.route}</Text> : null}
        {model ? <Text size="xs">Model: {model}</Text> : null}
        {note ? (
          <Text size="xs" c="dimmed">
            {note.text}
          </Text>
        ) : null}
        {agent.can_manage ? (
          <Group gap="xs" mt="auto">
            <Button size="xs" variant="default" onClick={onEdit} aria-label={`Edit ${agent.name}`}>
              Edit
            </Button>
            <Button size="xs" variant="subtle" onClick={onDelete} aria-label={`Delete ${agent.name}`}>
              Delete
            </Button>
          </Group>
        ) : null}
      </Stack>
    </Card>
  );
}

type Option = { value: string; label: string };

const toolClasses = ["shell", "file", "connector", "knowledge", "web"];

const planOptions: { value: PlanApproval; label: string }[] = [
  { value: "always", label: "Always" },
  { value: "risky", label: "When risky" },
  { value: "never", label: "Never" },
];

/** The options, then each saved id none of them offers, so opening the form never drops it. */
function withSaved(options: Option[], saved: readonly string[] = []): Option[] {
  const extra = saved.filter((id) => !options.some((option) => option.value === id));
  return [...options, ...extra.map((id) => ({ value: id, label: id }))];
}

function IdChecks(props: {
  label: string;
  options: Option[];
  value: string[];
  onChange: (value: string[]) => void;
  note?: string;
  error?: string | null;
}) {
  return (
    <Checkbox.Group label={props.label} value={props.value} onChange={props.onChange} error={props.error ?? undefined}>
      <Stack gap={4} mt={4}>
        {props.options.map((option) => (
          <Checkbox key={option.value} value={option.value} label={option.label} />
        ))}
        {props.note ? (
          <Text size="xs" c="dimmed">
            {props.note}
          </Text>
        ) : null}
      </Stack>
    </Checkbox.Group>
  );
}

function AgentDialog({ agent, onClose }: { agent?: AgentProfile; onClose: () => void }) {
  const api = useApi();
  const initialShare: ShareAsk =
    agent?.visibility === "team" || agent?.visibility === "everyone" ? agent.visibility : "private";
  const [draft, setDraft] = useState<AgentDraft>(agent ? draftOf(agent) : emptyDraft());
  const [shareScope, setShareScope] = useState<ShareAsk>(initialShare);
  const [shareTeams, setShareTeams] = useState<string[]>(agent?.team_ids ?? []);
  const [touched, setTouched] = useState(false);
  const [failure, setFailure] = useState("");
  const canShareQuery = useQuery({
    queryKey: [...PROVIDERS_KEY, "sharing"],
    queryFn: fetchCanShare,
  });
  const offerSharing = canShareQuery.data === true;
  const teamsQuery = useQuery({
    queryKey: teamsQueryKey(),
    queryFn: () => api.shares.teams(),
    enabled: offerSharing,
  });
  const teamList = teamsQuery.data ?? [];

  // The models the person's own and the workspace's accounts list. A model the
  // agent already has stays offered even when no account lists it any more.
  const providers = useQuery({ queryKey: providersQueryKey(), queryFn: () => api.providers.list() });
  const choices = modelChoices(providers.data ?? []);
  if (draft.model_id && !choices.some((c) => c.provider === draft.model_provider && c.model === draft.model_id)) {
    choices.push({ provider: draft.model_provider, model: draft.model_id });
  }
  const groups = [...new Set(choices.map((choice) => choice.provider))].map((provider) => ({
    group: provider,
    items: choices
      .filter((choice) => choice.provider === provider)
      .map((choice) => ({ value: choiceValue(choice), label: choice.model })),
  }));

  // The routes a reply can be written on, the same set chat offers. Chat caches a routes list it could
  // not load as null under the same key, which reads as a failed GET: the route is typed instead.
  const routesQuery = useQuery({ queryKey: gatewayRoutesQueryKey(), queryFn: () => api.gateway.routes() });
  const typeRoute = routesQuery.isError || routesQuery.data === null;
  const routeOptions = chatRoutes(routesQuery.data ?? []).map((route) => ({ value: route.name, label: route.name }));
  // The agent's own route stays offered when it is gone or no longer usable, so opening the form never drops it.
  if (agent?.route && !routeOptions.some((option) => option.value === agent.route)) {
    routeOptions.push({
      value: agent.route,
      label: routesQuery.isPending ? agent.route : `${agent.route} (not available)`,
    });
  }

  // The connectors the person has granted. The brain serves grants only, so the live client
  // reads them as the Connectors page does; api.connectors is the sample's.
  const connectorsQuery = useQuery({
    queryKey: api.live ? ["agent-connector-grants"] : connectorsQueryKey(),
    queryFn: () => (api.live ? liveGrants() : api.connectors.list()),
  });
  const connectorOptions = withSaved(
    [...new Set((connectorsQuery.data ?? []).map((grant) => grant.connector))].map((id) => ({
      value: id,
      label: KNOWN_CONNECTORS.find((known) => known.id === id)?.name ?? id,
    })),
    agent?.connector_ids,
  );
  const foldersQuery = useQuery({ queryKey: knowledgeFoldersQueryKey(), queryFn: () => api.knowledge.folders.list() });
  const folderOptions = withSaved(
    (foldersQuery.data ?? []).map((folder) => ({ value: folder.id, label: folder.name })),
    agent?.knowledge_folder_ids,
  );
  const toolOptions = withSaved(
    toolClasses.map((name) => ({ value: name, label: name })),
    agent?.tool_classes,
  );

  const payload = (): AgentInput => {
    const base = trimmedDraft(draft);
    if (!offerSharing || shareScope === "private") return base;
    base.visibility = shareScope;
    if (shareScope === "team") base.team_ids = shareTeams;
    return base;
  };

  const save = useWrite(
    () => {
      const body = payload();
      if (agent) {
        return api.agents.update(agent.id, savePatch(agent, draft, shareScope, shareTeams, offerSharing));
      }
      return api.agents.create(body);
    },
    [AGENTS_KEY],
    {
      shown: true,
      done: "Agent saved.",
      onSuccess: onClose,
      onError: (cause) => setFailure(agentProblem(cause)),
    },
  );

  const set = (patch: Partial<AgentDraft>) => {
    setDraft((current) => ({ ...current, ...patch }));
    setFailure("");
  };

  const problem = draftProblem(draft, api.live);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    setTouched(true);
    if (problem || save.isPending) return;
    setFailure("");
    save.mutate();
  };

  const nameError = nameProblem(draft.name);
  const showNameError = nameError !== null && (touched || draft.name.length > 0);
  const modelValue = draft.model_id ? choiceValue({ provider: draft.model_provider, model: draft.model_id }) : null;

  return (
    <Dialog opened onClose={onClose} title={agent ? `Edit ${agent.name}` : "New agent"} withCloseButton={false}>
      <form onSubmit={submit} noValidate>
        <Stack gap="md" className="agent-form-body">
          <Input
            label="Name"
            description={`1 to ${nameMax} characters. Unique among your agents.`}
            required
            data-autofocus
            value={draft.name}
            error={showNameError ? nameError : undefined}
            onChange={(event) => set({ name: event.currentTarget.value })}
          />
          <Input
            label="Description"
            description="Optional. Shown on the agent's card."
            value={draft.description}
            error={descriptionProblem(draft.description) ?? undefined}
            onChange={(event) => set({ description: event.currentTarget.value })}
          />
          <Textarea
            label="Instructions"
            description={`Added to the system text of every reply. ${draft.prompt_overlay.length} of ${overlayMax} characters`}
            minRows={4}
            value={draft.prompt_overlay}
            error={overlayProblem(draft.prompt_overlay) ?? undefined}
            onChange={(event) => set({ prompt_overlay: event.currentTarget.value })}
          />
          {typeRoute ? (
            <Input
              label="Route"
              description="Optional. The chain of models used when you pick none in the composer. Empty uses the default."
              placeholder="chat"
              value={draft.route}
              error={routeProblem(draft.route) ?? undefined}
              onChange={(event) => set({ route: event.currentTarget.value })}
            />
          ) : (
            <Select
              label="Route"
              description="Optional. The chain of models used when you pick none in the composer. Empty uses the default."
              placeholder="Default route"
              clearable
              disabled={routesQuery.isPending}
              data={routeOptions}
              value={draft.route || null}
              onChange={(value) => set({ route: value ?? "" })}
            />
          )}
          <Select
            label="Model"
            description="Optional. Tried first, on your own account of the provider or else the workspace's."
            placeholder="None, use the route"
            clearable
            searchable
            data={groups}
            value={modelValue}
            onChange={(value) => {
              const choice = value ? choiceOf(value) : null;
              set({ model_provider: choice?.provider ?? "", model_id: choice?.model ?? "" });
            }}
          />
          <Select
            label="Plan approval"
            description="When a task on this agent waits for you to approve its plan. Whatever you choose, a plan always waits if the agent can use a shell or files, the task read untrusted content, its budget is above $2, or the plan changed."
            allowDeselect={false}
            data={planOptions}
            value={draft.plan_approval}
            onChange={(value) => set({ plan_approval: (value ?? "risky") as PlanApproval })}
          />
          <IdChecks
            label="Tool classes"
            options={toolOptions}
            value={draft.tool_classes}
            onChange={(tool_classes) => set({ tool_classes })}
            error={listProblem(draft.tool_classes, "tool classes")}
          />
          <IdChecks
            label="Connectors"
            options={connectorOptions}
            value={draft.connector_ids}
            onChange={(connector_ids) => set({ connector_ids })}
            note={
              connectorsQuery.isError
                ? "Connectors could not be loaded."
                : connectorsQuery.data?.length === 0
                  ? "No connectors granted."
                  : undefined
            }
            error={listProblem(draft.connector_ids, "connectors")}
          />
          <IdChecks
            label="Knowledge folders"
            options={folderOptions}
            value={draft.knowledge_folder_ids}
            onChange={(knowledge_folder_ids) => set({ knowledge_folder_ids })}
            note={
              foldersQuery.isError
                ? "Knowledge folders could not be loaded."
                : foldersQuery.data?.length === 0
                  ? "No knowledge folders available."
                  : undefined
            }
            error={foldersProblem(draft.knowledge_folder_ids, api.live)}
          />
          <Textarea
            label="Check criteria"
            description="A JSON array. Each item is one check a task result must pass."
            minRows={3}
            value={draft.check_criteria}
            error={checkCriteriaProblem(draft.check_criteria) ?? undefined}
            onChange={(event) => set({ check_criteria: event.currentTarget.value })}
          />
          <Switch
            label="Available to pick"
            checked={draft.enabled}
            onChange={(event) => set({ enabled: event.currentTarget.checked })}
          />
          {offerSharing ? (
            <Stack gap="xs">
              <Text size="sm" fw={500}>
                Who can use this agent
              </Text>
              <Radio.Group value={shareScope} onChange={(value) => setShareScope(value as ShareAsk)}>
                <Stack gap={6}>
                  <Radio value="private" label="Only me" />
                  <Radio value="team" label="Teams" description="Members of the teams you choose can pick it." />
                  <Radio value="everyone" label="Workspace" description="Anyone in the workspace can pick it." />
                </Stack>
              </Radio.Group>
              {shareScope === "team" ? (
                <Stack gap={4}>
                  {teamList.map((team) => (
                    <Checkbox
                      key={team.id}
                      label={team.name}
                      checked={shareTeams.includes(team.id)}
                      onChange={() =>
                        setShareTeams((prev) =>
                          prev.includes(team.id) ? prev.filter((id) => id !== team.id) : [...prev, team.id],
                        )
                      }
                    />
                  ))}
                </Stack>
              ) : null}
            </Stack>
          ) : null}
          {failure ? (
            <Text role="alert" c="red" size="sm">
              {failure}
            </Text>
          ) : null}
        </Stack>
        <Group gap="xs" className="agent-form-footer">
          <Button type="submit" disabled={save.isPending || problem !== null}>
            {agent ? "Save agent" : "Create agent"}
          </Button>
          <Button type="button" variant="default" onClick={onClose}>
            Cancel
          </Button>
        </Group>
      </form>
    </Dialog>
  );
}
