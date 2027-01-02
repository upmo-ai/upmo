import { Group, Stack, Text, Title } from "@mantine/core";
import { useMutation, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useId, useState } from "react";
import {
  Badge,
  Button,
  ConfirmDialog,
  DataTable,
  EmptyState,
  PageHeader,
  Input,
  Select,
  StatusAlert,
  Table,
  type DataTableColumn,
} from "@upmo-ai/components";

import {
  BrainError,
  gatewayRoutesQueryKey,
  embeddingSettingQueryKey,
  modelRolesQueryKey,
  providerCatalogQueryKey,
  providerPricingQueryKey,
  providersQueryKey,
  useApi,
  type ChatDefaultChoice,
  type EmbeddingSetting,
  type GatewayRoute,
} from "../../app/api";
import { formatMicroUsd } from "../usage/format";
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
    meta: { shown: true, done: "Route removed." },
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

type CatalogRow = { key: string; account: string; account_id: string; model: string; kind: string; inputs: string[]; context: number; price: number | null; source: string; capabilities: string; lifecycle: string; usable: boolean };

function CatalogTable({ rows }: { rows: CatalogRow[] }) {
  const columns: DataTableColumn<CatalogRow>[] = [
    { key: "model", header: "Model", mono: true, render: (row) => row.model },
    { key: "account", header: "Account", render: (row) => row.account },
    { key: "kind", header: "Kind", render: (row) => row.kind || "Unknown" },
    { key: "inputs", header: "Inputs", render: (row) => row.inputs.join(", ") || "Unknown" },
    { key: "context", header: "Context window", render: (row) => row.context || "Unavailable" },
    { key: "price", header: "Effective price", render: (row) => formatMicroUsd(row.price) },
    { key: "source", header: "Price source", render: (row) => row.source },
    { key: "capabilities", header: "Capabilities", render: (row) => row.capabilities || "None" },
    { key: "status", header: "Status", render: (row) => row.usable ? "Available" : row.lifecycle || "Unavailable" },
  ];
  return <DataTable aria-label="Catalog models" caption="Catalog models and their effective prices." minWidth={1000} columns={columns} rows={rows} rowKey={(row) => row.key} />;
}

/** How the last embedding model change ended, read from the server so it survives a reload. */
function ReindexOutcome({ setting: { reindex, model } }: { setting: EmbeddingSetting }) {
  if (reindex?.state === "failed") {
    return (
      <div className="models-reindex">
        <StatusAlert tone="critical" title="Embedding model not changed">
          <div>{`${reindex.model}: ${reindex.error || "The reindex failed."}`}</div>
          {model !== "" ? <div>{`Search still uses ${model}.`}</div> : null}
        </StatusAlert>
      </div>
    );
  }
  if (reindex?.state === "done" && reindex.model === model) {
    return <StatusAlert tone="positive">{`Embedding model changed to ${model}.`}</StatusAlert>;
  }
  return null;
}

export function ModelsPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  const [problem, setProblem] = useState("");
  const [search, setSearch] = useState("");
  const [kind, setKind] = useState<string | null>(null);
  const [embeddingModel, setEmbeddingModel] = useState<string | null>(null);
  const [confirmEmbedding, setConfirmEmbedding] = useState(false);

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
  const embedding = useQuery({
    queryKey: embeddingSettingQueryKey(),
    queryFn: () => api.embedding.get(),
    refetchInterval: (query) => query.state.data?.reindex?.state === "running" ? 1000 : false,
  });
  const accounts = providers.data ?? [];
  const vendors = [...new Set(accounts.map((account) => account.pricing_provider || account.provider))];
  const catalogQueries = useQueries({
    queries: vendors.map((vendor) => ({
      queryKey: providerCatalogQueryKey(vendor),
      queryFn: () => api.providers.catalog(vendor),
    })),
  });
  const pricingTargets = accounts.flatMap((account) =>
    account.models.map((model) => ({ accountId: account.id, model })),
  );
  const pricingQueries = useQueries({
    queries: pricingTargets.map(({ accountId, model }) => ({
      queryKey: providerPricingQueryKey(accountId, model),
      queryFn: () => api.providers.pricing(accountId, model),
    })),
  });
  const routesOff = useMemberRoutesOff();

  const save = useMutation({
    meta: {
      shown: true,
      done: (_data: unknown, choice: ChatDefaultChoice | null) =>
        choice === null ? "Chat default cleared." : "Chat default saved.",
    },
    mutationFn: (choice: ChatDefaultChoice | null) =>
      choice === null ? api.models.clearChatDefault() : api.models.setChatDefault(choice),
    onMutate: () => setProblem(""),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: modelRolesQueryKey() }),
    onError: (error: Error) => setProblem(saveProblem(error)),
  });
  const estimate = useMutation({
    meta: { shown: true },
    mutationFn: (input: { account_id: string; model: string }) => api.embedding.estimate(input),
  });
  const updateEmbedding = useMutation({
    meta: { shown: true, done: "Embedding model change started." },
    mutationFn: (input: { account_id: string; model: string }) => api.embedding.update(input),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: embeddingSettingQueryKey() });
      setConfirmEmbedding(false);
    },
  });

  const rows = modelRows(accounts);
  const usableRows = rows.filter((row) => row.usable);
  const pickRoutes = defaultRoutes(routes.data ?? []);
  const accountName = (id: string) => accounts.find((account) => account.id === id)?.name ?? id;
  const chatRole = roles.data?.find((role) => role.role === "chat");
  const value = chatValue(chatRole);
  const catalogByVendor = new Map(vendors.map((vendor, index) => [vendor, catalogQueries[index]?.data ?? []]));
  const pricingByTarget = new Map(
    pricingTargets.map((target, index) => [`${target.accountId}\0${target.model}`, pricingQueries[index]?.data]),
  );
  const catalogRows = accounts.flatMap((account) => {
    const vendor = account.pricing_provider || account.provider;
    const catalog = catalogByVendor.get(vendor) ?? [];
    return account.models.map((model) => {
      const mapped = account.pricing_models?.[model] ?? model;
      const item = catalog.find((row) => row.model === mapped);
      const pricing = pricingByTarget.get(`${account.id}\0${model}`);
      const price = pricing?.rates.input ?? (item?.input_usd_per_mtok === null || item?.input_usd_per_mtok === undefined ? null : item.input_usd_per_mtok * 1_000_000);
      const rawSource = pricing?.sources.input;
      const source = rawSource === "override" ? "override" : rawSource === "none" || rawSource === undefined ? (item ? "catalog" : "unknown") : "catalog";
      const capabilities = item ? [item.tools && "tools", item.structured && "structured", item.reasoning && "reasoning"].filter(Boolean).join(", ") : "";
      return { key: `${account.id}/${model}`, account: account.name, account_id: account.id, model, kind: item?.kind ?? "unknown", inputs: item?.inputs ?? [], context: item?.context_window ?? 0, price, source, capabilities, lifecycle: item?.lifecycle ?? "Unavailable", usable: account.usable_models.includes(model) };
    });
  });
  const filteredCatalogRows = catalogRows.filter((row) => (kind === null || kind === "" || row.kind === kind) && `${row.model} ${row.account}`.toLowerCase().includes(search.toLowerCase()));
  const embeddingChoices = catalogRows.filter((row) => row.kind === "embedding").map((row) => ({ value: row.model, label: `${row.model} on ${row.account}` }));
  const selectedEmbedding = embeddingChoices.find((choice) => choice.value === embeddingModel)?.value ?? embedding.data?.model ?? embeddingChoices[0]?.value ?? null;
  const embeddingRow = catalogRows.find((row) => row.model === selectedEmbedding && row.kind === "embedding");

  const estimateMutate = estimate.mutate;
  const canEstimate = Boolean(embedding.data?.can_change && embeddingRow && !estimate.data && !estimate.isPending && !estimate.isError);
  const estimateAccountId = embeddingRow?.account_id;
  const estimateModel = embeddingRow?.model;

  useEffect(() => {
    if (canEstimate && estimateAccountId && estimateModel) {
      estimateMutate({ account_id: estimateAccountId, model: estimateModel });
    }
  }, [canEstimate, estimateAccountId, estimateModel, estimateMutate]);

  const choices = [
    { value: AUTOMATIC, label: "Default (automatic)" },
    ...(usableRows.length > 0
      ? [
          {
            group: "Models",
            items: usableRows.map((row) => ({
              value: modelValue(row.account_id, row.model),
              label: `${row.model} on ${row.account}${row.inputs.length > 1 ? ` (${row.inputs.join(", ")})` : ""}${row.reasoning ? " (reasoning)" : ""}`,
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

      <Stack gap="sm" component="section" aria-labelledby="catalog-models-heading">
        <Title order={2} id="catalog-models-heading">Catalog models</Title>
        {catalogQueries.some((query) => query.isError) ? (
          <StatusAlert tone="critical" title="Catalog models could not be loaded.">
            <Button size="compact-sm" onClick={() => void Promise.all(catalogQueries.map((query) => query.refetch()))}>Retry catalog models</Button>
          </StatusAlert>
        ) : providers.isPending || catalogQueries.some((query) => query.isPending) || pricingQueries.some((query) => query.isPending) ? (
          <Text c="dimmed" role="status">Loading catalog models</Text>
        ) : (
          <>
            {pricingQueries.some((query) => query.isError) ? <StatusAlert tone="critical">Effective prices could not be loaded. Unavailable prices are shown as Unknown.</StatusAlert> : null}
            <Group align="flex-end" wrap="wrap">
              <Input label="Search models" value={search} onChange={(event) => setSearch(event.currentTarget.value)} />
              <Select label="Kind" data={[{ value: "chat", label: "Chat" }, { value: "embedding", label: "Embedding" }]} value={kind} clearable onChange={(next) => { setKind(next); setSearch(""); }} />
            </Group>
            <CatalogTable rows={filteredCatalogRows} />
          </>
        )}
      </Stack>

      <Stack gap="sm" component="section" aria-labelledby="embeddings-heading">
        <Title order={2} id="embeddings-heading">Embeddings</Title>
        {embedding.isError ? <StatusAlert tone="critical">Embedding settings could not be loaded. <Button size="compact-sm" onClick={() => void embedding.refetch()}>Retry embedding settings</Button></StatusAlert> : null}
        {embedding.isPending ? <Text c="dimmed" role="status">Loading embedding settings</Text> : null}
        {embedding.data ? (
          <>
            {!embedding.data.can_change ? <Text c="dimmed">Read only</Text> : null}
            <Select label="Embedding model" data={embeddingChoices} value={selectedEmbedding} disabled={!embedding.data.can_change || embeddingChoices.length === 0} onChange={(next) => {
              setEmbeddingModel(next);
              const choice = catalogRows.find((row) => row.model === next && row.kind === "embedding");
              if (choice && next) estimate.mutate({ account_id: choice.account_id, model: next });
            }} />
            <Text>Document size: {estimate.data ? `${estimate.data.chunks} chunks, ${estimate.data.facts} facts` : "Unavailable"}. Estimated cost: {formatMicroUsd(estimate.data?.cost_micro_usd)}. Receiving provider: {estimate.data?.account.label ?? "Unavailable"}.</Text>
            {estimate.isError ? <StatusAlert tone="critical">Embedding estimate could not be loaded.</StatusAlert> : null}
            {embedding.data.reindex?.state === "running" ? <Text>Reindexing: progress {embedding.data.reindex.done} of {embedding.data.reindex.total}</Text> : null}
            <ReindexOutcome setting={embedding.data} />
            {embedding.data.can_change ? <Button disabled={!embeddingRow || estimate.isPending || !estimate.data} onClick={() => setConfirmEmbedding(true)}>Change embedding model</Button> : null}
            <ConfirmDialog opened={confirmEmbedding} title="Change embedding model" body="This starts a full reindex." action="Confirm" busy={updateEmbedding.isPending} onClose={() => setConfirmEmbedding(false)} onConfirm={() => {
              if (embeddingRow) updateEmbedding.mutate({ account_id: embeddingRow.account_id, model: embeddingRow.model });
            }}>
              {estimate.data ? <Text>Document size: {estimate.data.chunks} chunks, {estimate.data.facts} facts. Estimated cost: {formatMicroUsd(estimate.data.cost_micro_usd)}. Receiving provider: {estimate.data.account.label}.</Text> : null}
              {updateEmbedding.isError ? <StatusAlert tone="critical">{updateEmbedding.error instanceof BrainError && updateEmbedding.error.error ? updateEmbedding.error.error : "Embedding model could not be changed."}</StatusAlert> : null}
            </ConfirmDialog>
          </>
        ) : null}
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
