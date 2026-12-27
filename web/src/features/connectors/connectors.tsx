import { Card, Group, SimpleGrid, Stack, Text, ThemeIcon, Title } from "@mantine/core";
import { IconPlug, IconPlus, IconSearch } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useState } from "react";
import { Button, ConfirmDialog, ConnectorCard, Input, StatusAlert } from "@upmo-ai/components";

import { BrainError, CONNECTORS_KEY, connectorsQueryKey, useApi, type ConnectorGrant } from "../../app/api";
import { withStepUp } from "../../app/passkeys";
import { memberConnectorsOffCopy, useMemberSwitchOff } from "../models/member-routes";
import { ConnectorRulesRow } from "./connector-rules";

export interface KnownConnector {
  id: string;
  name: string;
  description: string;
}

// A refused grant write, with the brain's error code so withStepUp can see "sign in again".
export async function grantError(res: Response, message: string): Promise<BrainError> {
  const body: unknown = await res.json().catch(() => null);
  const code = body && typeof body === "object" && "error" in body ? String(body.error) : undefined;
  return new BrainError(res.status, code, message);
}

/** GET /api/connector-grants on the brain. A failed read rejects, so the page shows the error. */
export async function liveGrants(): Promise<ConnectorGrant[]> {
  const res = await fetch("/api/connector-grants", { credentials: "include" });
  if (!res.ok) throw new Error("Failed to load connectors.");
  const body: unknown = await res.json().catch(() => null);
  if (!Array.isArray(body)) throw new Error("Failed to load connectors.");
  return body as ConnectorGrant[];
}

/**
 * Live only: agents do not read connector grants yet, so a saved grant is not applied.
 * The stub is a demo of the finished product, so it shows no notice.
 */
export function EnforcementNotice() {
  return (
    <StatusAlert tone="attention">
      Not enforced yet. Agents do not use connectors yet, so these permissions are saved but not applied.
    </StatusAlert>
  );
}

export const KNOWN_CONNECTORS: KnownConnector[] = [
  { id: "github", name: "GitHub", description: "Repositories, issues and pull requests" },
  { id: "gitlab", name: "GitLab", description: "Repositories, merge requests and pipelines" },
  { id: "slack", name: "Slack", description: "Workspaces, channels and messaging" },
  { id: "discord", name: "Discord", description: "Server channels, announcements and bots" },
  { id: "google-calendar", name: "Google Calendar", description: "Events and scheduling" },
  { id: "gmail", name: "Gmail", description: "Read and compose emails" },
  { id: "google-drive", name: "Google Drive", description: "Docs, sheets, and workspace storage" },
  { id: "notion", name: "Notion", description: "Pages, databases and workspaces" },
  { id: "linear", name: "Linear", description: "Issues, cycles and projects" },
  { id: "jira", name: "Jira", description: "Projects, tickets and sprints" },
  { id: "asana", name: "Asana", description: "Projects, tasks and team workflows" },
  { id: "supabase", name: "Supabase", description: "PostgreSQL database and storage" },
  { id: "hubspot", name: "HubSpot", description: "CRM contacts, deals and tickets" },
  { id: "sentry", name: "Sentry", description: "Error tracking and performance alerts" },
  { id: "stripe", name: "Stripe", description: "Invoices, subscriptions and payments" },
  { id: "mcp", name: "MCP Server", description: "Model Context Protocol endpoint" },
];

export function ConnectorsPage() {
  return <ConnectorsView live={useApi().live} />;
}

function ConnectorsView({ live }: { live: boolean }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const navigate = useNavigate();

  const grantsQuery = useQuery({
    queryKey: live ? ["connectors-live-data"] : connectorsQueryKey(),
    queryFn: () => (live ? liveGrants() : api.connectors.list()),
  });

  const grants = grantsQuery.data ?? [];
  // Saved grants stay listed while the switch is off; the brain refuses changes to them.
  const connectorsOff = useMemberSwitchOff("allow_member_connectors");
  const [disconnectTarget, setDisconnectTarget] = useState<ConnectorGrant | null>(null);
  const [search, setSearch] = useState("");

  const filteredGrants = grants.filter((grant) => {
    if (!search.trim()) return true;
    const q = search.toLowerCase().trim();
    const tool = toolMeta(grant.connector);
    return (
      tool.name.toLowerCase().includes(q) ||
      tool.description.toLowerCase().includes(q) ||
      grant.connector.toLowerCase().includes(q)
    );
  });

  const removeMutation = useMutation({
    mutationFn: async (connector: string) => {
      if (live) {
        await withStepUp(async () => {
          const res = await fetch(`/api/connector-grants/${connector}`, {
            method: "DELETE",
            credentials: "include",
          });
          if (!res.ok) throw await grantError(res, "Failed to disconnect");
        });
        return;
      }
      return api.connectors.remove(connector);
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: CONNECTORS_KEY });
      if (live) {
        await queryClient.invalidateQueries({ queryKey: ["connectors-live"] });
        await queryClient.invalidateQueries({ queryKey: ["connectors-live-data"] });
      }
      setDisconnectTarget(null);
    },
  });

  const toolMeta = (id: string) => {
    return KNOWN_CONNECTORS.find((t) => t.id === id) ?? { id, name: id, description: "External connector" };
  };
  const disconnectName = disconnectTarget ? toolMeta(disconnectTarget.connector).name : "this tool";

  return (
    <Stack gap="lg" className="identity-page">
      <Group justify="space-between" align="center" wrap="wrap" gap="md">
        <Stack gap={4}>
          <Title order={1}>Connectors</Title>
          <Text c="dimmed" size="sm">
            GitHub, email, calendar and any MCP server. Choose what agents may do with each connector.
          </Text>
          {live ? <EnforcementNotice /> : null}
          {connectorsOff ? <StatusAlert tone="attention">{memberConnectorsOffCopy}</StatusAlert> : null}
        </Stack>
        <Group gap="sm" wrap="wrap">
          {grants.length > 0 && (
            <Input
              placeholder="Search connectors..."
              leftSection={<IconSearch size={16} aria-hidden="true" />}
              size="sm"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              style={{ width: 220 }}
            />
          )}
          {/* The empty card carries the one Add connector while nothing is connected. */}
          {connectorsOff || (grantsQuery.isSuccess && grants.length === 0) ? null : (
            <Button
              component={Link}
              to="/connectors/new"
              leftSection={<IconPlus size={16} aria-hidden="true" />}
            >
              Add connector
            </Button>
          )}
        </Group>
      </Group>

      {grantsQuery.isPending ? (
        <Text c="dimmed" size="sm" role="status">
          Loading connectors
        </Text>
      ) : grantsQuery.isError ? (
        <Group gap="xs">
          <Text role="alert" c="red">
            {grantsQuery.error.message}
          </Text>
          <Button type="button" variant="default" size="xs" onClick={() => void grantsQuery.refetch()}>
            Retry
          </Button>
        </Group>
      ) : grants.length === 0 ? (
        <Card withBorder radius="lg" padding="xl" style={{ borderStyle: "dashed" }}>
          <Stack align="center" gap="sm" py={48}>
            <ThemeIcon variant="light" size={48} radius="lg" color="teal">
              <IconPlug size={24} aria-hidden="true" />
            </ThemeIcon>
            <Title order={3}>Connect your tools</Title>
            <Text c="dimmed" size="sm" maw={360} ta="center">
              Nothing is connected yet. Add your first connector to choose what agents may do with it.
            </Text>
            {connectorsOff ? null : (
              <Button
                mt="xs"
                component={Link}
                to="/connectors/new"
                leftSection={<IconPlus size={16} aria-hidden="true" />}
              >
                Add connector
              </Button>
            )}
          </Stack>
        </Card>
      ) : filteredGrants.length === 0 ? (
        <Card withBorder radius="lg" padding="xl">
          <Text c="dimmed" ta="center">
            No connectors found matching &ldquo;{search}&rdquo;.
          </Text>
        </Card>
      ) : (
        <SimpleGrid cols={{ base: 1, sm: 2, lg: 3 }} spacing="md">
          {filteredGrants.map((grant) => {
            const tool = toolMeta(grant.connector);
            const global = grant.scope === "global";
            const locked = global || connectorsOff;
            return (
              <Stack key={grant.connector} gap="xs">
                <ConnectorCard
                  data-testid={`connector-card-${grant.connector}`}
                  id={grant.connector}
                  name={tool.name}
                  description={tool.description}
                  resourceScope={grant.resource_scope}
                  resourceIds={grant.resource_ids}
                  changes={grant.changes}
                  onEdit={
                    locked
                      ? undefined
                      : () =>
                          void navigate({
                            to: "/connectors/$connectorId/edit",
                            params: { connectorId: grant.connector },
                          })
                  }
                  onDisconnect={locked ? undefined : () => setDisconnectTarget(grant)}
                />
                {live ? (
                  // Rules are not served by the live API yet, so none are shown.
                  <Text size="xs" c="dimmed">
                    Rules are not available.
                  </Text>
                ) : (
                  <ConnectorRulesRow connector={grant.connector} name={tool.name} readOnly={global} />
                )}
              </Stack>
            );
          })}
        </SimpleGrid>
      )}

      {/* Disconnect Confirm Dialog */}
      <ConfirmDialog
        opened={Boolean(disconnectTarget)}
        title={disconnectTarget ? `Disconnect ${toolMeta(disconnectTarget.connector).name}` : "Disconnect connector"}
        body={`This deletes your saved permissions for ${disconnectName}. Agents cannot use ${disconnectName} without them.`}
        action="Disconnect connector"
        destructive
        busy={removeMutation.isPending}
        onClose={() => setDisconnectTarget(null)}
        onConfirm={() => {
          if (disconnectTarget) {
            removeMutation.mutate(disconnectTarget.connector);
          }
        }}
      />
    </Stack>
  );
}
