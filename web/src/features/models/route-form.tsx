import { Group, Stack, Text } from "@mantine/core";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { useRef, useState } from "react";
import { Button, Input, PageHeader, Select, StatusAlert } from "@upmo-ai/components";

import {
  BrainError,
  GATEWAY_ROUTES_KEY,
  gatewayRoutesQueryKey,
  providersQueryKey,
  useApi,
  type GatewayRoute,
  type RouteHopInput,
} from "../../app/api";
import { modelChoices, type ModelChoice } from "../chat/picks";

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

function problemOf(error: Error): string {
  if (error instanceof BrainError && error.error) return error.error;
  return "Could not save the route.";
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

/** The edit form for a route the person may change. It keeps what the last save returned. */
export function RouteForm({ route, choices }: { route: GatewayRoute & { id: string }; choices: readonly ModelChoice[] }) {
  const api = useApi();
  const queryClient = useQueryClient();
  // The route as last loaded or saved.
  const [loaded, setLoaded] = useState(route);
  const [name, setName] = useState(route.name);
  const [rows, setRows] = useState<StepRow[]>(() => rowsOf(route));
  const [problem, setProblem] = useState("");
  const [saved, setSaved] = useState(false);

  const save = useMutation({
    mutationFn: () => api.gateway.updateRoute(loaded.id, { name: name.trim(), hops: buildRouteHops(rows) }),
    onMutate: () => {
      setProblem("");
      setSaved(false);
    },
    onSuccess: async (fresh) => {
      // The returned steps carry new link ids; saving again with no edits keeps them all.
      setLoaded({ ...fresh, id: loaded.id });
      setName(fresh.name);
      setRows(rowsOf(fresh));
      setSaved(true);
      await queryClient.invalidateQueries({ queryKey: GATEWAY_ROUTES_KEY });
    },
    onError: (error: Error) => setProblem(problemOf(error)),
  });

  const incomplete = rows.some((row) => row.link_id === null && (row.account_id === "" || row.model === ""));
  const blocked = name.trim() === "" || rows.length === 0 || incomplete || save.isPending;

  return (
    <Stack gap="lg" className="models-page">
      <PageHeader title={`Edit route ${loaded.name}`} description="Name the route and choose the models it tries, in order." />
      {problem !== "" ? <StatusAlert tone="critical">{problem}</StatusAlert> : null}
      {saved ? <StatusAlert tone="positive">Route saved.</StatusAlert> : null}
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
  return <RouteForm key={route.id} route={{ ...route, id: route.id }} choices={modelChoices(providers.data ?? [])} />;
}
