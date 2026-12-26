import { Group, Stack, Text, Title } from "@mantine/core";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useId, useState } from "react";
import {
  Badge,
  Button,
  ConfirmDialog,
  DataTable,
  EmptyState,
  PageHeader,
  Select,
  StatusAlert,
  Table,
  type DataTableColumn,
} from "@upmo-ai/components";

import {
  BrainError,
  gatewayRoutesQueryKey,
  modelRolesQueryKey,
  providersQueryKey,
  useApi,
  type ChatDefaultChoice,
  type GatewayRoute,
} from "../../app/api";
import { StepUpCanceled, StepUpRefused } from "../../app/passkeys";
import { ShellIcon } from "../../ui/icons";
import { useMemberRoutesOff } from "./member-routes";
import { AUTOMATIC, chatValue, defaultRoutes, modelRows, modelValue, roleLine, routeValue, type ModelRow } from "./rules";

import "./models.css";

/** Where the route comes from: the workspace's own installed routes, or the person's. */
function RouteBadge({ route }: { route: GatewayRoute }) {
  const label = route.installed ? "Installed" : route.is_owner ? "Yours" : "";
  if (label === "") return null;
  return (
    <Badge variant="light" size="sm" radius="xl">
      {label}
    </Badge>
  );
}

function HopsCell({
  route,
  open,
  onToggle,
}: {
  route: GatewayRoute;
  open: boolean;
  onToggle: () => void;
}) {
  const panel = useId();
  const count = route.hops.length;
  if (count === 0) {
    return (
      <Text size="sm" c="dimmed">
        No hops
      </Text>
    );
  }
  const hops = [...route.hops].sort((a, b) => a.position - b.position);
  // The visible text leads the accessible name, which adds the route.
  const label = `${open ? "Hide" : "Show"} ${count} ${count === 1 ? "hop" : "hops"}`;
  return (
    <Stack gap="xs" align="flex-start">
      <Button
        variant="subtle"
        size="compact-sm"
        aria-label={`${label} for ${route.name}`}
        aria-expanded={open}
        aria-controls={panel}
        onClick={onToggle}
      >
        {label}
      </Button>
      <div id={panel} hidden={!open} className="models-hops">
        {open ? (
          <Table aria-label={`Hops for ${route.name}`} highlightOnHover={false} stickyHeader={false}>
            <Table.Thead>
              <Table.Tr>
                <Table.Th ta="right">Position</Table.Th>
                <Table.Th>Adapter</Table.Th>
                <Table.Th>Model</Table.Th>
                <Table.Th ta="right">Weight</Table.Th>
                <Table.Th ta="right">Retry</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {hops.map((hop) => (
                <Table.Tr key={hop.position}>
                  <Table.Num>{hop.position}</Table.Num>
                  <Table.Mono>{hop.adapter}</Table.Mono>
                  {hop.unavailable ? <Table.Td>Unavailable step</Table.Td> : <Table.Mono>{hop.model}</Table.Mono>}
                  <Table.Num>{hop.weight}</Table.Num>
                  <Table.Num>{hop.retry}</Table.Num>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        ) : null}
      </div>
    </Stack>
  );
}

function RoutesTable({ routes, routesOff }: { routes: GatewayRoute[]; routesOff: boolean }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const [opened, setOpened] = useState<ReadonlySet<string>>(new Set());
  const [removing, setRemoving] = useState<GatewayRoute | null>(null);
  const [removeProblem, setRemoveProblem] = useState("");

  const remove = useMutation({
    mutationFn: (id: string) => api.gateway.removeRoute(id),
    onMutate: () => setRemoveProblem(""),
    onSuccess: async () => {
      setRemoving(null);
      await queryClient.invalidateQueries({ queryKey: gatewayRoutesQueryKey() });
    },
    onError: (error: Error) =>
      setRemoveProblem(
        error instanceof StepUpCanceled || error instanceof StepUpRefused
          ? error.message
          : error instanceof BrainError && error.error
            ? error.error
            : "Could not delete the route.",
      ),
  });

  function toggle(name: string) {
    setOpened((current) => {
      const next = new Set(current);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  }

  const columns: DataTableColumn<GatewayRoute>[] = [
    {
      key: "name",
      header: "Name",
      mono: true,
      render: (route) => (
        <Group gap="xs" wrap="nowrap">
          {route.name}
          {routesOff && route.is_owner && route.visibility === "private" ? (
            <Badge variant="light" size="sm">
              Turned off by your workspace
            </Badge>
          ) : route.usable ? null : (
            <Badge variant="light" size="sm">
              Inactive
            </Badge>
          )}
        </Group>
      ),
    },
    {
      key: "capability",
      header: "Capability",
      render: (route) => (
        <Badge variant="light" size="sm" radius="xl">
          {route.capability}
        </Badge>
      ),
    },
    {
      key: "decision",
      header: "Decision",
      render: (route) =>
        route.decision === "" ? (
          <Text size="sm" c="dimmed">
            None
          </Text>
        ) : (
          <Badge variant="light" size="sm" radius="xl">
            {route.decision}
          </Badge>
        ),
    },
    {
      key: "hops",
      header: "Hops",
      render: (route) => (
        <HopsCell route={route} open={opened.has(route.name)} onToggle={() => toggle(route.name)} />
      ),
    },
    { key: "source", header: "Source", render: (route) => <RouteBadge route={route} /> },
    {
      key: "actions",
      header: "Actions",
      render: (route) =>
        route.id && route.can_manage && !route.installed ? (
          <Group gap="xs" wrap="nowrap">
            <Button
              component={Link}
              to={`/settings/models/routes/${encodeURIComponent(route.id)}/edit`}
              variant="subtle"
              size="compact-sm"
              aria-label={`Edit ${route.name}`}
            >
              Edit
            </Button>
            <Button
              variant="subtle"
              size="compact-sm"
              aria-label={`Delete ${route.name}`}
              onClick={() => {
                setRemoveProblem("");
                setRemoving(route);
              }}
            >
              Delete
            </Button>
          </Group>
        ) : null,
    },
  ];

  return (
    <>
      <DataTable
        aria-label="Routes"
        caption="Each route tries its hops in order. Open a route to see them."
        minWidth={640}
        columns={columns}
        rows={routes}
        rowKey={(route) => route.name}
      />
      <ConfirmDialog
        opened={removing !== null}
        title={removing ? `Delete route ${removing.name}?` : "Delete route"}
        body="Chat and agents that use it fall back to the automatic order."
        action="Delete route"
        destructive
        busy={remove.isPending}
        onClose={() => setRemoving(null)}
        onConfirm={() => {
          if (removing?.id) remove.mutate(removing.id);
        }}
      >
        {removeProblem !== "" ? (
          <StatusAlert tone="critical" title="Could not delete">
            {removeProblem}
          </StatusAlert>
        ) : null}
      </ConfirmDialog>
    </>
  );
}

function ModelsTable({
  rows,
  saving,
  onSetDefault,
}: {
  rows: ModelRow[];
  saving: boolean;
  onSetDefault: (row: ModelRow) => void;
}) {
  const columns: DataTableColumn<ModelRow>[] = [
    { key: "model", header: "Model", mono: true, render: (row) => row.model },
    { key: "account", header: "Account", render: (row) => row.account },
    {
      key: "availability",
      header: "Availability",
      render: (row) =>
        row.usable ? (
          <Badge variant="light" size="sm" radius="xl">
            Available
          </Badge>
        ) : (
          <Text size="sm" c="dimmed">
            {row.reason}
          </Text>
        ),
    },
    {
      key: "default",
      header: "Default",
      render: (row) =>
        row.usable ? (
          <Button
            variant="subtle"
            size="compact-sm"
            aria-label={`Set ${row.model} on ${row.account} as default`}
            disabled={saving}
            onClick={() => onSetDefault(row)}
          >
            Set as default
          </Button>
        ) : null,
    },
  ];
  return (
    <DataTable
      aria-label="Models"
      caption="Usable models come first. A model you cannot use says why."
      minWidth={640}
      columns={columns}
      rows={rows}
      rowKey={(row) => row.key}
    />
  );
}

/** Why a save or clear was refused, in the words the brain sent when it sent some. */
function saveProblem(error: Error): string {
  if (error instanceof StepUpCanceled) return error.message;
  if (error instanceof StepUpRefused) return error.message;
  if (error instanceof BrainError && error.error) return error.error;
  return "Could not save your chat default.";
}

export function ModelsPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  const [problem, setProblem] = useState("");

  const routes = useQuery({
    queryKey: gatewayRoutesQueryKey(),
    queryFn: () => api.gateway.routes(),
  });
  const providers = useQuery({
    queryKey: providersQueryKey(),
    queryFn: () => api.providers.list(),
  });
  const roles = useQuery({
    queryKey: modelRolesQueryKey(),
    queryFn: () => api.models.roles(),
  });
  const routesOff = useMemberRoutesOff();

  const save = useMutation({
    mutationFn: (choice: ChatDefaultChoice | null) =>
      choice === null ? api.models.clearChatDefault() : api.models.setChatDefault(choice),
    onMutate: () => setProblem(""),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: modelRolesQueryKey() }),
    onError: (error: Error) => setProblem(saveProblem(error)),
  });

  const accounts = providers.data ?? [];
  const rows = modelRows(accounts);
  const usableRows = rows.filter((row) => row.usable);
  const pickRoutes = defaultRoutes(routes.data ?? []);
  const accountName = (id: string) => accounts.find((account) => account.id === id)?.name ?? id;
  const chatRole = roles.data?.find((role) => role.role === "chat");
  const value = chatValue(chatRole);

  const choices = [
    { value: AUTOMATIC, label: "Default (automatic)" },
    ...(usableRows.length > 0
      ? [
          {
            group: "Models",
            items: usableRows.map((row) => ({
              value: modelValue(row.account_id, row.model),
              label: `${row.model} on ${row.account}`,
            })),
          },
        ]
      : []),
    ...(pickRoutes.length > 0
      ? [{ group: "Routes", items: pickRoutes.map((route) => ({ value: routeValue(route.id ?? ""), label: `Route ${route.name}` })) }]
      : []),
  ];

  function pick(next: string | null) {
    if (next === null || next === value) return;
    if (next === AUTOMATIC) {
      save.mutate(null);
      return;
    }
    if (next.startsWith("route:")) {
      save.mutate({ route_id: next.slice("route:".length) });
      return;
    }
    const row = usableRows.find((candidate) => modelValue(candidate.account_id, candidate.model) === next);
    if (row) save.mutate({ account_id: row.account_id, model_id: row.model });
  }

  return (
    <Stack gap="lg" className="models-page">
      <PageHeader
        title="Models and routes"
        description="The models you can use and which one your chats use by default. Only the chat default can be changed here."
      />

      <Stack gap="sm" component="section" aria-labelledby="models-default-heading">
        <Title order={2} id="models-default-heading">
          Chat default
        </Title>
        {roles.isError ? <StatusAlert tone="critical">Model roles could not be loaded.</StatusAlert> : null}
        {problem !== "" ? <StatusAlert tone="critical">{problem}</StatusAlert> : null}
        <Group gap="sm" align="flex-end" wrap="wrap">
          <div className="models-default-picker">
            <Select
            label="Chat default"
            data={choices}
            value={value}
            placeholder={chatRole?.state === "stale" ? "Saved choice no longer available" : undefined}
            disabled={roles.isPending || roles.isError || save.isPending}
            allowDeselect={false}
            onChange={pick}
            />
          </div>
          {chatRole?.source === "saved" ? (
            <Button variant="default" disabled={save.isPending} onClick={() => save.mutate(null)}>
              Clear
            </Button>
          ) : null}
        </Group>
        {roles.data ? (
          <ul aria-label="Roles" className="models-roles">
            {roles.data.map((role) => (
              <li key={role.role}>
                <Text size="sm">{roleLine(role, accountName)}</Text>
              </li>
            ))}
          </ul>
        ) : null}
      </Stack>

      <Stack gap="sm" component="section" aria-labelledby="models-models-heading">
        <Title order={2} id="models-models-heading">
          Models
        </Title>
        {providers.isError ? (
          <StatusAlert tone="critical">Models could not be loaded.</StatusAlert>
        ) : providers.isPending ? (
          <Text c="dimmed" role="status">
            Loading models
          </Text>
        ) : rows.length === 0 ? (
          <EmptyState
            title="No models yet"
            description="Models show up here once a provider is connected."
            icon={<ShellIcon concept="nav.settings" size={24} />}
          />
        ) : (
          <ModelsTable
            rows={rows}
            saving={save.isPending}
            onSetDefault={(row) => save.mutate({ account_id: row.account_id, model_id: row.model })}
          />
        )}
      </Stack>

      <Stack gap="sm" component="section" aria-labelledby="models-advanced-heading">
        <Title order={2} id="models-advanced-heading">
          Advanced
        </Title>
        <Group gap="sm" justify="space-between" align="center" wrap="wrap">
          <Text size="sm" c="dimmed">
            Routes. Installed ones are read only.
          </Text>
          {routesOff ? null : (
            <Button component={Link} to="/settings/models/routes/new" variant="default">
              New route
            </Button>
          )}
        </Group>
        {routes.isError ? (
          <StatusAlert tone="critical">Routes could not be loaded.</StatusAlert>
        ) : routes.isPending ? (
          <Text c="dimmed" role="status">
            Loading routes
          </Text>
        ) : routes.data.length === 0 ? (
          <EmptyState
            title="No routes yet"
            description="Routes show up here once the gateway has been set up."
            icon={<ShellIcon concept="nav.settings" size={24} />}
          />
        ) : (
          <RoutesTable routes={routes.data} routesOff={routesOff} />
        )}
      </Stack>
    </Stack>
  );
}
