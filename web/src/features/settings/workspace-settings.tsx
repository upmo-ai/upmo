import { Group, Stack, Text, Title } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Button, Input, PageHeader, Panel, Select, Switch } from "@upmo-ai/components";

import {
  agentsQueryKey,
  gatewayRoutesQueryKey,
  usageLimitsQueryKey,
  useApi,
  type EditableLimitKind,
  type UsageLimits,
} from "../../app/api";
import { workspaceUpdate, type WorkspaceSwitches } from "../../app/brain-api";
import { WORKSPACE_KEY } from "../../app/shell";
import { memberWrite } from "../identity/members";
import { WORKSPACE_SETTINGS_KEY } from "../models/member-routes";
import { microToUsdText, usdToMicro } from "../providers/models";
import { formatMicroUsd } from "../usage/format";

const unavailableAgent = "Current agent (unavailable)";

const switchRows: [keyof WorkspaceSwitches, string, string | undefined][] = [
  ["allow_member_routes", "Members can have their own routes", undefined],
  ["allow_member_connectors", "Members can have their own connectors", undefined],
  ["allow_member_agents", "Members can have their own agents", undefined],
  [
    "audit_client_details",
    "Record IP address and user agent in audit events",
    "When this is off, new audit events leave both empty. Events already recorded do not change.",
  ],
];
const readOnlyNote = "Viewing and editing raw monthly limits requires usage:view.";

function message(cause: unknown) {
  return cause instanceof Error ? cause.message : "Try again.";
}

function LoadError({ text, retry }: { text: string; retry: () => void }) {
  return (
    <Group gap="xs">
      <Text role="alert" c="red">
        {text}
      </Text>
      <Button type="button" variant="default" size="xs" onClick={retry}>
        Retry
      </Button>
    </Group>
  );
}

export function WorkspaceSettingsPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  const settings = useQuery({ queryKey: WORKSPACE_SETTINGS_KEY, queryFn: () => api.workspace() });
  const agents = useQuery({ queryKey: agentsQueryKey(), queryFn: () => api.agents.list() });
  const limits = useQuery({ queryKey: usageLimitsQueryKey(), queryFn: () => api.usageLimits() });
  const [typed, setTyped] = useState<{ name: string; agentId: string } | null>(null);
  // A switch is set here only once the person moves it, so a save keeps a fresh value they never touched.
  const [switches, setSwitches] = useState<WorkspaceSwitches>({});
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  const [saving, setSaving] = useState(false);

  const form = typed ?? (settings.data ? { name: settings.data.name, agentId: settings.data.default_agent_id ?? "" } : null);
  const current = settings.data?.default_agent_id ?? null;
  const agentChoices = [
    { value: "", label: "None" },
    ...(agents.data ?? []).map((agent) => ({ value: agent.id, label: agent.name })),
    // A saved agent the list no longer shows stays chosen, so Save never clears it by accident.
    ...(current && agents.data && !agents.data.some((agent) => agent.id === current)
      ? [{ value: current, label: unavailableAgent }]
      : []),
  ];

  async function run(action: () => Promise<void>) {
    setSaving(true);
    setSaved(false);
    try {
      await action();
      setError("");
      setSaved(true);
    } catch (cause) {
      setError(message(cause));
    } finally {
      setSaving(false);
    }
  }

  function save(name: string, agentId: string, moved: WorkspaceSwitches) {
    return async () => {
      // A fresh read, so a change someone else made to a field this page does not edit is kept.
      const body = workspaceUpdate(await api.workspace(), name, agentId, moved);
      if (api.live) await memberWrite("/api/workspace", "PUT", body);
      else await api.updateWorkspace(body);
      setSwitches({});
      await queryClient.invalidateQueries({ queryKey: WORKSPACE_KEY });
      await queryClient.invalidateQueries({ queryKey: WORKSPACE_SETTINGS_KEY });
      await queryClient.invalidateQueries({ queryKey: gatewayRoutesQueryKey() });
    };
  }

  return (
    <Stack gap="lg" className="settings-content">
      <PageHeader title="Workspace" />
      {settings.isError ? <LoadError text="Could not load workspace settings." retry={() => void settings.refetch()} /> : null}
      {agents.isError ? <LoadError text="Could not load agents." retry={() => void agents.refetch()} /> : null}
      {form ? (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            void run(save(form.name, form.agentId, switches));
          }}
        >
          <Stack gap="sm">
            <Input
              label="Name"
              value={form.name}
              onChange={(event) => setTyped({ ...form, name: event.currentTarget.value })}
            />
            <Select
              label="Default agent"
              value={form.agentId}
              allowDeselect={false}
              data={agentChoices}
              onChange={(next) => setTyped({ ...form, agentId: next ?? "" })}
            />
            {switchRows.map(([field, label, description]) => (
              <Switch
                key={field}
                label={label}
                description={description}
                checked={switches[field] ?? settings.data?.[field] ?? true}
                onChange={(event) => {
                  const checked = event.currentTarget.checked;
                  setSwitches((moved) => ({ ...moved, [field]: checked }));
                }}
              />
            ))}
            {error ? (
              <Text role="alert" c="red">
                {error}
              </Text>
            ) : null}
            {saved ? <Text role="status">Workspace saved.</Text> : null}
            <Group>
              <Button type="submit" disabled={saving || !agents.isSuccess || !settings.isSuccess}>
                Save workspace
              </Button>
            </Group>
          </Stack>
        </form>
      ) : null}
      {limits.isError ? <LoadError text="Could not load monthly limits." retry={() => void limits.refetch()} /> : null}
      {limits.data ? <MonthlyLimits limits={limits.data} /> : null}
    </Stack>
  );
}

function MonthlyLimits({ limits }: { limits: UsageLimits }) {
  const { rows } = limits;
  return (
    <Panel p="md" aria-label="Monthly limits">
      <Title order={2} size="h4" mb="xs">
        Monthly limits
      </Title>
      {rows ? (
        <Stack gap="md">
          {/* own.workspace_limit_micro_usd is the effective limit (capped by the ceiling), so only the rows prefill. */}
          <LimitRow kind="workspace" label="Workspace limit" amount={rows.find((row) => row.kind === "workspace")?.amount_micro_usd ?? null} />
          <LimitRow
            kind="person_default"
            label="Default per-person limit"
            amount={rows.find((row) => row.kind === "person_default")?.amount_micro_usd ?? null}
          />
        </Stack>
      ) : (
        <Stack gap="xs">
          <Text size="sm">Effective workspace limit</Text>
          <Text size="sm" fw={600}>
            {limits.own.workspace_limit_micro_usd === null ? "None" : formatMicroUsd(limits.own.workspace_limit_micro_usd)}
          </Text>
          <Text size="sm" c="dimmed">
            {readOnlyNote}
          </Text>
        </Stack>
      )}
    </Panel>
  );
}

function LimitRow({ kind, label, amount }: { kind: EditableLimitKind; label: string; amount: number | null }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const [typed, setTyped] = useState<string | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const value = typed ?? (amount === null ? "" : microToUsdText(amount));
  const name = label.charAt(0).toLowerCase() + label.slice(1);

  async function put(amountMicroUsd: number | null) {
    setBusy(true);
    try {
      await api.setUsageLimit(kind, amountMicroUsd);
      setError("");
      setTyped(null);
      await queryClient.invalidateQueries({ queryKey: usageLimitsQueryKey() });
    } catch (cause) {
      setError(message(cause));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Stack gap="xs">
      <Input label={label} inputMode="decimal" value={value} onChange={(event) => setTyped(event.currentTarget.value)} />
      {error ? (
        <Text role="alert" c="red" size="sm">
          {error}
        </Text>
      ) : null}
      <Group gap="xs">
        <Button
          type="button"
          size="xs"
          disabled={busy}
          onClick={() => {
            const micro = usdToMicro(value);
            if (micro === null) {
              setError("Enter an amount in USD, 0 or more, with at most 6 decimals.");
              return;
            }
            void put(micro);
          }}
        >
          {`Save ${name}`}
        </Button>
        {amount !== null ? (
          <Button type="button" size="xs" variant="default" disabled={busy} onClick={() => void put(null)}>
            {`Clear ${name}`}
          </Button>
        ) : null}
      </Group>
    </Stack>
  );
}
