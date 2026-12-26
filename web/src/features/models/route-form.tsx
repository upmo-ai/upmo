import { Group, Stack, Text, Title } from "@mantine/core";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { useRef, useState } from "react";
import { Button, Checkbox, Input, PageHeader, Radio, Select, StatusAlert } from "@upmo-ai/components";

import {
  BrainError,
  GATEWAY_ROUTES_KEY,
  PROVIDERS_KEY,
  gatewayRoutesQueryKey,
  providersQueryKey,
  teamsQueryKey,
  useApi,
  type GatewayRoute,
  type RouteHopInput,
  type RouteVisibility,
} from "../../app/api";
import { StepUpCanceled, StepUpRefused } from "../../app/passkeys";
import { modelChoices, type ModelChoice } from "../chat/picks";
import { fetchCanShare } from "../providers/sharing";
import { memberRoutesOffCopy, useMemberRoutesOff } from "./member-routes";

import "./models.css";

const LIST_PATH = "/settings/models";

/**
 * One step row of the form. link_id is set while the row is the loaded step,
 * unchanged; a new or changed row has none and names its account and model.
 */
export type StepRow = {
  key: string;
  link_id: string | null;
  account_id: string;
  model: string;
  unavailable: boolean;
};

/** The route's steps as rows, in position order. */
export function rowsOf(route: GatewayRoute): StepRow[] {
  return [...route.hops]
    .sort((a, b) => a.position - b.position)
    .map((hop) => ({
      key: hop.link_id,
      link_id: hop.link_id,
      account_id: hop.account_id ?? "",
      model: hop.model,
      unavailable: hop.unavailable,
    }));
}

/**
 * The steps a save sends, in the order shown, positions 1..n. A kept step is
 * its link and position only, so the server keeps everything else it stores;
 * a new or changed step is its account, model and position, so the server
 * applies its defaults.
 */
export function buildRouteHops(rows: readonly StepRow[]): RouteHopInput[] {
  return rows.map((row, index) =>
    row.link_id !== null
      ? { link_id: row.link_id, position: index + 1 }
      : { account_id: row.account_id, model: row.model, position: index + 1 },
  );
}

function choiceValue(account_id: string, model: string): string {
  return `${account_id}/${model}`;
}

/** The picker's options: usable models grouped by provider, plus the row's own model when no longer offered. */
function pickerData(choices: readonly ModelChoice[], row: StepRow) {
  const groups = [...new Set(choices.map((choice) => choice.provider))].map((provider) => ({
    group: provider,
    items: choices
      .filter((choice) => choice.provider === provider)
      .map((choice) => ({ value: choice.value, label: `${choice.model} on ${choice.account}` })),
  }));
  const current = row.account_id !== "" && row.model !== "" ? choiceValue(row.account_id, row.model) : "";
  if (current !== "" && !choices.some((choice) => choice.value === current)) {
    return [{ group: "This step", items: [{ value: current, label: row.model }] }, ...groups];
  }
  return groups;
}

function problemOf(error: Error, fallback: string): string {
  if (error instanceof StepUpCanceled) return error.message;
  if (error instanceof StepUpRefused) return error.message;
  if (error instanceof BrainError && error.error) return error.error;
  return fallback;
}

const CHANGED = "This route changed since you opened it. Review the steps and save again.";

/** The stored route is still the one the form loaded: same name, same steps in the same order. */
function sameRoute(fresh: GatewayRoute, loaded: GatewayRoute): boolean {
  const steps = (route: GatewayRoute) =>
    [...route.hops]
      .sort((a, b) => a.position - b.position)
      .map((hop) => hop.link_id)
      .join(",");
  return fresh.name === loaded.name && steps(fresh) === steps(loaded);
}

function BackToModels() {
  return (
    <div>
      <Button component={Link} to={LIST_PATH} variant="default">
        Back to Models and routes
      </Button>
    </div>
  );
}

function StepList({
  rows,
  choices,
  onChange,
}: {
  rows: StepRow[];
  choices: readonly ModelChoice[];
  onChange: (rows: StepRow[]) => void;
}) {
  const newKey = useRef(0);

  function move(index: number, by: number) {
    const next = [...rows];
    const [row] = next.splice(index, 1);
    if (row) next.splice(index + by, 0, row);
    onChange(next);
  }

  function pick(index: number, value: string | null) {
    const choice = choices.find((item) => item.value === value);
    const row = rows[index];
    if (!row || !choice) return;
    // A step picked anew is no longer the stored one: it is sent as a new step.
    onChange(rows.map((item, at) => (at === index ? { ...row, link_id: null, account_id: choice.account_id, model: choice.model } : item)));
  }

  return (
    <Stack gap="sm">
      <Text size="sm">A route tries these steps in order and moves to the next one when a step fails.</Text>
      <ol aria-label="Steps" className="models-steps">
        {rows.map((row, index) => {
          const step = index + 1;
          return (
            <li key={row.key}>
              <Group gap="xs" align="flex-end" wrap="wrap">
                {row.unavailable ? (
                  <Text size="sm">Unavailable step</Text>
                ) : (
                  <Select
                    className="models-step-picker"
                    label={`Step ${step}`}
                    placeholder="Choose a model"
                    searchable
                    allowDeselect={false}
                    data={pickerData(choices, row)}
                    value={row.account_id !== "" && row.model !== "" ? choiceValue(row.account_id, row.model) : null}
                    onChange={(value) => pick(index, value)}
                  />
                )}
                {index > 0 ? (
                  <Button variant="subtle" size="compact-sm" aria-label={`Move step ${step} up`} onClick={() => move(index, -1)}>
                    Move up
                  </Button>
                ) : null}
                {index < rows.length - 1 ? (
                  <Button variant="subtle" size="compact-sm" aria-label={`Move step ${step} down`} onClick={() => move(index, 1)}>
                    Move down
                  </Button>
                ) : null}
                <Button
                  variant="subtle"
                  size="compact-sm"
                  aria-label={`Remove step ${step}`}
                  onClick={() => onChange(rows.filter((_, at) => at !== index))}
                >
                  Remove
                </Button>
              </Group>
            </li>
          );
        })}
      </ol>
      <div>
        <Button
          variant="default"
          onClick={() => {
            newKey.current += 1;
            onChange([...rows, { key: `new-${newKey.current}`, link_id: null, account_id: "", model: "", unavailable: false }]);
          }}
        >
          Add step
        </Button>
      </div>
    </Stack>
  );
}

/** What a Save did: wrote the route, found it changed since the form loaded, or found it gone. */
type SaveResult =
  | { kind: "saved"; route: GatewayRoute }
  | { kind: "stale"; route: GatewayRoute }
  | { kind: "gone" };

/**
 * The form for one route: a new one when route is null, otherwise the one the
 * person may change. It keeps what the last save returned.
 */
export function RouteForm({
  route,
  choices,
  choicesReady,
  onRetryChoices,
}: {
  route: (GatewayRoute & { id: string }) | null;
  choices: readonly ModelChoice[];
  /** False until the providers behind the choices have loaded: the form saves nothing before then. */
  choicesReady: boolean;
  /** Set while the providers behind the choices failed to load: the form shows Retry. */
  onRetryChoices?: () => void;
}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  // The route as last loaded or saved; null while it is a new one.
  const [loaded, setLoaded] = useState(route);
  const [name, setName] = useState(route?.name ?? "");
  const [rows, setRows] = useState<StepRow[]>(() => (route ? rowsOf(route) : []));
  const [problem, setProblem] = useState("");
  const [saved, setSaved] = useState(false);
  const [gone, setGone] = useState(false);

  const save = useMutation<SaveResult, Error>({
    mutationFn: async () => {
      const hops = buildRouteHops(rows);
      if (loaded === null) {
        // The brain refuses a route with no capability, and the editor makes chat routes.
        const made = await api.gateway.createRoute({ name: name.trim(), capability: "chat", decision: "", hops });
        return { kind: "saved", route: made };
      }
      // Nobody else's change is overwritten: the stored route is read again right before the save.
      const fresh = (await api.gateway.routes()).find((item) => item.id === loaded.id);
      if (!fresh) return { kind: "gone" };
      if (!sameRoute(fresh, loaded)) return { kind: "stale", route: fresh };
      return { kind: "saved", route: await api.gateway.updateRoute(loaded.id, { name: name.trim(), hops }) };
    },
    onMutate: () => {
      setProblem("");
      setSaved(false);
    },
    onSuccess: async (result) => {
      if (result.kind === "gone") {
        setGone(true);
        return;
      }
      if (result.kind === "stale" && loaded !== null) {
        setProblem(CHANGED);
        setLoaded({ ...result.route, id: loaded.id });
        setName(result.route.name);
        setRows(rowsOf(result.route));
        return;
      }
      await queryClient.invalidateQueries({ queryKey: GATEWAY_ROUTES_KEY });
      if (loaded === null) {
        await navigate({ to: LIST_PATH });
        return;
      }
      // The returned steps carry new link ids; saving again with no edits keeps them all.
      setLoaded({ ...result.route, id: loaded.id });
      setName(result.route.name);
      setRows(rowsOf(result.route));
      setSaved(true);
    },
    onError: (error: Error) => setProblem(problemOf(error, "Could not save the route.")),
  });

  const incomplete = rows.some((row) => row.link_id === null && (row.account_id === "" || row.model === ""));
  const blocked = name.trim() === "" || rows.length === 0 || incomplete || save.isPending || !choicesReady;

  if (gone) {
    return (
      <Stack gap="md" className="models-page">
        <PageHeader title="Edit route" />
        <Text>This route no longer exists.</Text>
        <BackToModels />
      </Stack>
    );
  }

  return (
    <Stack gap="lg" className="models-page">
      <PageHeader
        title={loaded === null ? "New route" : `Edit route ${loaded.name}`}
        description="Name the route and choose the models it tries, in order."
      />
      {problem !== "" ? <StatusAlert tone="critical">{problem}</StatusAlert> : null}
      {saved ? <StatusAlert tone="positive">Route saved.</StatusAlert> : null}
      {onRetryChoices ? (
        <StatusAlert
          tone="critical"
          actions={
            <Button type="button" size="xs" variant="default" onClick={onRetryChoices}>
              Retry
            </Button>
          }
        >
          Providers could not be loaded.
        </StatusAlert>
      ) : null}
      <Input label="Name" value={name} onChange={(event) => setName(event.currentTarget.value)} />
      <StepList rows={rows} choices={choices} onChange={setRows} />
      <Group gap="sm">
        <Button disabled={blocked} onClick={() => save.mutate()}>
          Save
        </Button>
        <Button component={Link} to={LIST_PATH} variant="subtle">
          Cancel
        </Button>
      </Group>
    </Stack>
  );
}

/**
 * Who may use the route, for a person the brain lets share. It offers what the
 * brain would allow and nothing else: Only me is the owner's to pick.
 */
function ShareBlock({ route }: { route: GatewayRoute & { id: string } }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const canShare = useQuery({ queryKey: [...PROVIDERS_KEY, "sharing"], queryFn: fetchCanShare });
  const teams = useQuery({
    queryKey: teamsQueryKey(),
    queryFn: () => api.shares.teams(),
    enabled: canShare.data === true,
  });
  const [visibility, setVisibility] = useState<RouteVisibility>(route.visibility);
  const [teamIds, setTeamIds] = useState<string[]>(route.team_ids);
  const [problem, setProblem] = useState("");
  const [shared, setShared] = useState(false);

  const share = useMutation({
    mutationFn: () =>
      api.gateway.shareRoute(route.id, { visibility, team_ids: visibility === "team" ? teamIds : [] }),
    onMutate: () => {
      setProblem("");
      setShared(false);
    },
    onSuccess: async (fresh) => {
      setVisibility(fresh.visibility);
      setTeamIds(fresh.team_ids);
      setShared(true);
      await queryClient.invalidateQueries({ queryKey: GATEWAY_ROUTES_KEY });
    },
    onError: (error: Error) => setProblem(problemOf(error, "Could not share the route.")),
  });

  if (canShare.data !== true) return null;
  const teamList = teams.data ?? [];
  const blocked = (visibility === "team" && teamIds.length === 0) || share.isPending;

  return (
    <Stack gap="sm" component="section" aria-labelledby="route-share-heading">
      <Title order={2} id="route-share-heading" size="h4">
        Who can use this route
      </Title>
      {problem !== "" ? <StatusAlert tone="critical">{problem}</StatusAlert> : null}
      {shared ? <StatusAlert tone="positive">Sharing saved.</StatusAlert> : null}
      <Radio.Group value={visibility} onChange={(value) => setVisibility(value as RouteVisibility)}>
        <Stack gap="xs">
          {route.is_owner ? <Radio value="private" label="Only me" /> : null}
          <Radio value="team" label="Teams" description="Members of the teams you choose can use it." />
          <Radio value="everyone" label="Everyone" description="Anyone in the workspace can use it." />
        </Stack>
      </Radio.Group>
      {visibility === "team" ? (
        teamList.length === 0 ? (
          <Text size="sm" c="dimmed">
            There are no teams yet. Make one under Teams first.
          </Text>
        ) : (
          <Stack gap="xs">
            {teamList.map((team) => (
              <Checkbox
                key={team.id}
                label={team.name}
                checked={teamIds.includes(team.id)}
                onChange={() =>
                  setTeamIds((current) =>
                    current.includes(team.id) ? current.filter((id) => id !== team.id) : [...current, team.id],
                  )
                }
              />
            ))}
          </Stack>
        )
      ) : null}
      <div>
        <Button variant="default" disabled={blocked} onClick={() => share.mutate()}>
          Save sharing
        </Button>
      </div>
    </Stack>
  );
}

export function NewRoutePage() {
  const api = useApi();
  const providers = useQuery({ queryKey: providersQueryKey(), queryFn: () => api.providers.list() });
  const routesOff = useMemberRoutesOff();
  if (routesOff) {
    return (
      <Stack gap="md" className="models-page">
        <PageHeader title="New route" />
        <Text>{memberRoutesOffCopy}</Text>
        <BackToModels />
      </Stack>
    );
  }
  return (
    <RouteForm
      route={null}
      choices={modelChoices(providers.data ?? [])}
      choicesReady={providers.isSuccess}
      onRetryChoices={providers.isError ? () => void providers.refetch() : undefined}
    />
  );
}

export function EditRoutePage() {
  const api = useApi();
  const { routeId } = useParams({ strict: false }) as { routeId?: string };
  const routes = useQuery({ queryKey: gatewayRoutesQueryKey(), queryFn: () => api.gateway.routes() });
  const providers = useQuery({ queryKey: providersQueryKey(), queryFn: () => api.providers.list() });

  if (routes.isError) {
    return (
      <Stack gap="md" className="models-page">
        <PageHeader title="Edit route" />
        <StatusAlert tone="critical">Routes could not be loaded.</StatusAlert>
        <BackToModels />
      </Stack>
    );
  }
  if (routes.isPending) {
    return (
      <Stack gap="md" className="models-page">
        <PageHeader title="Edit route" />
        <Text c="dimmed" role="status">
          Loading route
        </Text>
      </Stack>
    );
  }
  const route = routes.data.find((item) => item.id === routeId);
  // The server refuses these edits too; the page stays honest on a stale or typed URL.
  if (!route?.id || route.installed || !route.can_manage) {
    return (
      <Stack gap="md" className="models-page">
        <PageHeader title="Edit route" />
        <Text>You cannot edit this route.</Text>
        <BackToModels />
      </Stack>
    );
  }
  return (
    <Stack gap="xl" className="models-page">
      <RouteForm
        key={`form-${route.id}`}
        route={{ ...route, id: route.id }}
        choices={modelChoices(providers.data ?? [])}
        choicesReady={providers.isSuccess}
        onRetryChoices={providers.isError ? () => void providers.refetch() : undefined}
      />
      <ShareBlock key={`share-${route.id}`} route={{ ...route, id: route.id }} />
    </Stack>
  );
}
