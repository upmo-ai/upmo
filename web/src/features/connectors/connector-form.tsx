import { Card, Group, PasswordInput, Stack, Text, Title } from "@mantine/core";
import { IconArrowLeft, IconSearch } from "@tabler/icons-react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { useState } from "react";
import {
  Badge,
  BrandMark,
  BrandTileGrid,
  Button,
  ConnectWizard,
  Input,
  Radio,
  StatusAlert,
  TestConnectionPanel,
  type TestConnectionState,
} from "@upmo-ai/components";

import {
  CONNECTORS_KEY,
  connectorsQueryKey,
  useApi,
  type ConnectorGrant,
  type TestResult,
} from "../../app/api";
import { withStepUp } from "../../app/passkeys";
import { memberConnectorsOffCopy, useMemberSwitchOff } from "../models/member-routes";
import { EnforcementNotice, grantError, KNOWN_CONNECTORS, liveGrants } from "./connectors";

interface ConnectorFormPageProps {
  mode: "create" | "edit";
}

interface ConnectorFormProps {
  mode: "create" | "edit";
  existing?: ConnectorGrant;
  /** The saved grants. In create mode an added connector opens in edit mode instead. */
  grants: ConnectorGrant[];
  live: boolean;
}

// The brain refuses a create over a saved grant (409) and an edit of a missing one (412).
const refusedSave: Record<number, string> = {
  409: "This connector is already added. Open it from Connectors to change its permissions.",
  412: "This connector is no longer added. Add it again from Connectors.",
};

type StepKey = "tool" | "auth" | "permissions" | "review";

export function ConnectorForm({ mode, existing, grants, live }: ConnectorFormProps) {
  const api = useApi();
  const queryClient = useQueryClient();
  const navigate = useNavigate();

  // A live brain has no connection test and stores no credentials, so it has no
  // Authentication step. Every step index comes from this list.
  const stepKeys: StepKey[] = live
    ? ["tool", "permissions", "review"]
    : ["tool", "auth", "permissions", "review"];

  const [activeStep, setActiveStep] = useState<number>(
    mode === "edit" ? stepKeys.indexOf("permissions") : 0,
  );
  const goNext = (from: StepKey) => setActiveStep(stepKeys.indexOf(from) + 1);
  const goBack = (from: StepKey) => setActiveStep(stepKeys.indexOf(from) - 1);
  const added = new Set(grants.map((grant) => grant.connector));
  // Until a tile is picked, GitHub is the default unless it is added. Derived from the
  // grants, so a refreshed list never leaves an added tool picked or GitHub unpicked.
  const [pickedTool, setPickedTool] = useState<string>();
  const selectedTool = existing?.connector ?? pickedTool ?? (added.has("github") ? "" : "github");
  const [toolSearch, setToolSearch] = useState<string>("");

  const filteredTools = KNOWN_CONNECTORS.filter((tool) => {
    if (!toolSearch.trim()) return true;
    const q = toolSearch.toLowerCase().trim();
    return (
      tool.name.toLowerCase().includes(q) ||
      tool.description.toLowerCase().includes(q) ||
      tool.id.toLowerCase().includes(q)
    );
  }).map((tool) => (added.has(tool.id) ? { ...tool, adapter: "Added" } : tool));

  // Credentials
  const [authToken, setAuthToken] = useState<string>("");
  const [serverEndpoint, setServerEndpoint] = useState<string>(
    selectedTool === "mcp" ? "http://localhost:8000/sse" : "",
  );

  // Scope & Policies
  const [reach, setReach] = useState<"all" | "these">(existing?.resource_scope ?? "all");
  const [resourceIdsInput, setResourceIdsInput] = useState<string>(
    (existing?.resource_ids ?? []).join(", "),
  );
  const [changesPolicy, setChangesPolicy] = useState<"ask" | "allow" | "block">(
    existing?.changes ?? "ask",
  );

  // Validation
  const [testResult, setTestResult] = useState<TestResult | null>(null);
  const [isTesting, setIsTesting] = useState<boolean>(false);
  const [submitError, setSubmitError] = useState<string>("");

  const toolMeta = (id: string) => {
    return (
      KNOWN_CONNECTORS.find((t) => t.id === id) ?? {
        id,
        name: id,
        description: "External connector",
      }
    );
  };

  const selectedToolInfo = toolMeta(mode === "edit" ? (existing?.connector ?? "") : selectedTool);

  const handleSelectTool = (id: string) => {
    if (mode === "edit") return;
    if (added.has(id)) {
      void navigate({ to: "/connectors/$connectorId/edit", params: { connectorId: id } });
      return;
    }
    setPickedTool(id);
    setAuthToken("");
    setServerEndpoint(id === "mcp" ? "http://localhost:8000/sse" : "");
    setTestResult(null);
  };

  // The stub only: a live brain has no test route, so the wizard never offers one there.
  const runTestConnection = async () => {
    setIsTesting(true);
    setSubmitError("");
    try {
      const result = await api.connectors.test({
        connector: selectedTool,
        token: authToken.trim() || undefined,
        endpoint: serverEndpoint.trim() || undefined,
      });
      setTestResult(result);
    } catch (err: unknown) {
      setTestResult({
        ok: false,
        error: err instanceof Error ? err.message : "Connection probe failed",
      });
    } finally {
      setIsTesting(false);
    }
  };

  const saveMutation = useMutation({
    meta: { shown: true, done: "Connector saved." },
    mutationFn: async () => {
      setSubmitError("");
      const ids = resourceIdsInput
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);

      const targetConnector = mode === "edit" ? existing?.connector : selectedTool;
      if (!targetConnector) throw new Error("Missing connector ID");

      const payload: ConnectorGrant = {
        connector: targetConnector,
        scope: existing?.scope ?? "own",
        resource_scope: reach,
        resource_ids: reach === "these" ? ids : [],
        changes: changesPolicy,
      };

      if (live) {
        await withStepUp(async () => {
          const res = await fetch(`/api/connector-grants/${targetConnector}`, {
            method: "PUT",
            credentials: "include",
            // If-Match: * edits only a saved grant; without it the brain only creates.
            headers: {
              "Content-Type": "application/json",
              ...(mode === "edit" ? { "If-Match": "*" } : {}),
            },
            body: JSON.stringify({
              resource_scope: payload.resource_scope,
              resource_ids: payload.resource_ids,
              changes: payload.changes,
            }),
          });
          if (!res.ok) throw await grantError(res, refusedSave[res.status] ?? "Failed to save connector");
        });
        return payload;
      }
      return api.connectors.put(payload);
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: CONNECTORS_KEY });
      if (live) {
        await queryClient.invalidateQueries({ queryKey: ["connectors-live"] });
        await queryClient.invalidateQueries({ queryKey: ["connectors-live-data"] });
      }
      await navigate({ to: "/connectors" });
    },
    onError: (err: Error) => {
      setSubmitError(err.message || "Failed to save connector");
    },
  });

  const canProceedStep1 = mode === "edit" || Boolean(selectedTool);
  const canProceedStep2 = true;
  const canProceedStep3 = reach === "all" || resourceIdsInput.trim().length > 0;
  const canSubmit = (live || testResult?.ok === true) && !saveMutation.isPending;

  const testState: TestConnectionState = isTesting
    ? "testing"
    : testResult === null
      ? "idle"
      : testResult.ok
        ? "success"
        : "error";
  const testErrorMessage =
    testResult?.error || "Failed to reach connector service. Check credentials.";

  const toolStep = (
    <Card withBorder radius="lg" padding="lg">
      <Stack gap="md">
        <Group justify="space-between" align="center" wrap="wrap" gap="sm">
          <div>
            <Text fw={600} size="sm">
              Select Tool
            </Text>
            <Text size="xs" c="dimmed">
              Choose an external tool, integration, or Model Context Protocol endpoint.
            </Text>
          </div>
          <Input
            placeholder="Filter tools..."
            leftSection={<IconSearch size={16} aria-hidden="true" />}
            size="sm"
            value={toolSearch}
            onChange={(e) => setToolSearch(e.target.value)}
            style={{ width: 220 }}
          />
        </Group>

        {filteredTools.length === 0 ? (
          <Card withBorder radius="md" padding="md">
            <Text c="dimmed" size="sm" ta="center">
              No connectors found matching &ldquo;{toolSearch}&rdquo;.
            </Text>
          </Card>
        ) : (
          <BrandTileGrid
            items={filteredTools}
            selectedId={selectedTool}
            onSelect={handleSelectTool}
            kind="connector"
          />
        )}

        <Group justify="space-between" mt="md">
          <Button component={Link} to="/connectors" variant="subtle">
            Cancel
          </Button>
          <Button
            disabled={!canProceedStep1}
            onClick={() => goNext("tool")}
          >
            Continue
          </Button>
        </Group>
      </Stack>
    </Card>
  );

  const authStep = (
    <Card withBorder radius="lg" padding="lg">
      <Stack gap="md">
        <Group gap="md">
          <BrandMark brand={selectedToolInfo.id} size={40} />
          <Stack gap={2}>
            <Text fw={600} size="lg">
              {selectedToolInfo.name} Authentication
            </Text>
            <Text size="xs" c="dimmed">
              {selectedToolInfo.description}
            </Text>
          </Stack>
        </Group>

        {selectedTool === "mcp" ? (
          <>
            <Input
              label="MCP Server Endpoint URL"
              required
              size="md"
              description="HTTP SSE URL or WebSocket server providing Model Context Protocol tools."
              placeholder="http://localhost:8000/sse"
              value={serverEndpoint}
              onChange={(e) => {
                setServerEndpoint(e.target.value);
                setTestResult(null);
              }}
            />
            <PasswordInput
              label="Bearer Token (Optional)"
              size="md"
              description="Sent in the Authorization header for protected endpoints."
              placeholder="Bearer token or secret"
              value={authToken}
              onChange={(e) => {
                setAuthToken(e.target.value);
                setTestResult(null);
              }}
            />
          </>
        ) : selectedTool === "github" ? (
          <PasswordInput
            label="GitHub Personal Access Token"
            required
            size="md"
            description="Token with repo, read:org, and workflow scopes. Used only to test the connection."
            placeholder="ghp_..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "gitlab" ? (
          <>
            <Input
              label="GitLab Host URL (Optional)"
              size="md"
              description="Defaults to https://gitlab.com. Enter your self-hosted URL if applicable."
              placeholder="https://gitlab.example.com"
              value={serverEndpoint}
              onChange={(e) => {
                setServerEndpoint(e.target.value);
                setTestResult(null);
              }}
            />
            <PasswordInput
              label="GitLab Personal Access Token"
              required
              size="md"
              description="Token with api or read_api scopes. Used only to test the connection."
              placeholder="glpat-..."
              value={authToken}
              onChange={(e) => {
                setAuthToken(e.target.value);
                setTestResult(null);
              }}
            />
          </>
        ) : selectedTool === "slack" ? (
          <PasswordInput
            label="Slack Bot Token"
            required
            size="md"
            description="OAuth Bot User token starting with xoxb-."
            placeholder="xoxb-..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "discord" ? (
          <PasswordInput
            label="Discord Bot Token"
            required
            size="md"
            description="Bot user token from the Discord Developer Portal."
            placeholder="MTE..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "supabase" ? (
          <>
            <Input
              label="Supabase Project URL"
              required
              size="md"
              description="Your project API URL (e.g. https://xyzcompany.supabase.co)."
              placeholder="https://your-project.supabase.co"
              value={serverEndpoint}
              onChange={(e) => {
                setServerEndpoint(e.target.value);
                setTestResult(null);
              }}
            />
            <PasswordInput
              label="Supabase Service Role Key or API Key"
              required
              size="md"
              description="Secret service role key for database operations."
              placeholder="eyJhbGciOi..."
              value={authToken}
              onChange={(e) => {
                setAuthToken(e.target.value);
                setTestResult(null);
              }}
            />
          </>
        ) : selectedTool === "stripe" ? (
          <PasswordInput
            label="Stripe Secret API Key"
            required
            size="md"
            description="Restricted or secret key starting with sk_live_ or sk_test_."
            placeholder="sk_live_..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "hubspot" ? (
          <PasswordInput
            label="HubSpot Private App Access Token"
            required
            size="md"
            description="Private app token with CRM scopes starting with pat-."
            placeholder="pat-na1-..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "asana" ? (
          <PasswordInput
            label="Asana Personal Access Token"
            required
            size="md"
            description="Personal access token generated from Asana developer console."
            placeholder="1/120..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "sentry" ? (
          <>
            <Input
              label="Sentry Organization Slug"
              required
              size="md"
              description="The slug identifier of your Sentry organization."
              placeholder="my-org"
              value={serverEndpoint}
              onChange={(e) => {
                setServerEndpoint(e.target.value);
                setTestResult(null);
              }}
            />
            <PasswordInput
              label="Sentry User Auth Token"
              required
              size="md"
              description="User or custom integration token starting with sntrys_."
              placeholder="sntrys_..."
              value={authToken}
              onChange={(e) => {
                setAuthToken(e.target.value);
                setTestResult(null);
              }}
            />
          </>
        ) : selectedTool === "notion" ? (
          <PasswordInput
            label="Notion Integration Secret"
            required
            size="md"
            description="Internal integration token starting with secret_."
            placeholder="secret_..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "linear" ? (
          <PasswordInput
            label="Linear API Key"
            required
            size="md"
            description="Personal API key starting with lin_api_."
            placeholder="lin_api_..."
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        ) : selectedTool === "jira" ? (
          <>
            <Input
              label="Atlassian Cloud Site URL"
              required
              size="md"
              description="Your Jira cloud workspace URL."
              placeholder="https://company.atlassian.net"
              value={serverEndpoint}
              onChange={(e) => {
                setServerEndpoint(e.target.value);
                setTestResult(null);
              }}
            />
            <PasswordInput
              label="Atlassian API Token"
              required
              size="md"
              description="API token generated from your Atlassian account security page."
              placeholder="API token"
              value={authToken}
              onChange={(e) => {
                setAuthToken(e.target.value);
                setTestResult(null);
              }}
            />
          </>
        ) : (
          <PasswordInput
            label="OAuth Client Secret or Token"
            size="md"
            description="API key or OAuth credential for service authentication."
            placeholder="API Key / Token"
            value={authToken}
            onChange={(e) => {
              setAuthToken(e.target.value);
              setTestResult(null);
            }}
          />
        )}

        <Group justify="space-between" mt="md">
          {mode === "create" ? (
            <Button
              variant="subtle"
              leftSection={<IconArrowLeft size={16} />}
              onClick={() => goBack("auth")}
            >
              Back
            </Button>
          ) : (
            <Button component={Link} to="/connectors" variant="subtle">
              Cancel
            </Button>
          )}
          <Button
            disabled={!canProceedStep2}
            onClick={() => goNext("auth")}
          >
            Continue
          </Button>
        </Group>
      </Stack>
    </Card>
  );

  const permissionsStep = (
    <Card withBorder radius="lg" padding="lg">
      <Stack gap="md">
        <Title order={3} size="h4">
          Permissions & Scope
        </Title>

        <div>
          <Text fw={600} size="sm" mb={4}>
            Reach
          </Text>
          <Text size="xs" c="dimmed" mb="xs">
            Determine whether agents can access all resources in this tool or only specific items.
          </Text>
          <Radio.Group
            value={reach}
            onChange={(val) => {
              setReach(val as "all" | "these");
              setTestResult(null);
            }}
          >
            <Stack gap="xs">
              <Radio
                value="all"
                label="All resources in this tool"
                description={
                  live
                    ? "Agents can work with all items in this tool."
                    : "Agents can read and interact with all items accessible to this token."
                }
              />
              <Radio
                value="these"
                label="Only these specific resources"
                description="Restrict access strictly to the IDs or repository names listed below."
              />
            </Stack>
          </Radio.Group>
        </div>

        {reach === "these" && (
          <Input
            label="Resource IDs"
            size="md"
            description="Comma-separated IDs or repository names (e.g. org/repo, #general, team-calendar)."
            placeholder="e.g. upmo/web, #general, team-calendar"
            value={resourceIdsInput}
            onChange={(e) => {
              setResourceIdsInput(e.target.value);
              setTestResult(null);
            }}
          />
        )}

        <div>
          <Text fw={600} size="sm" mb={4}>
            Changes policy
          </Text>
          <Text size="xs" c="dimmed" mb="xs">
            How should write or modification operations (e.g. sending messages, creating pull requests) be handled?
          </Text>
          <Radio.Group
            value={changesPolicy}
            onChange={(val) => {
              setChangesPolicy(val as "ask" | "allow" | "block");
              setTestResult(null);
            }}
          >
            <Stack gap="xs">
              <Radio
                value="ask"
                label="Ask first"
                description="Human confirmation is required before mutating any resource."
              />
              <Radio
                value="allow"
                label="Allow"
                description="Agents can perform edits directly without requesting manual approval."
              />
              <Radio
                value="block"
                label="Block"
                description="Agents cannot create or edit anything. Deleting always asks first."
              />
            </Stack>
          </Radio.Group>
        </div>

        <Group justify="space-between" mt="md">
          {live && mode === "edit" ? (
            // Permissions is the first step of a live edit: nothing to go back to.
            <Button component={Link} to="/connectors" variant="subtle">
              Cancel
            </Button>
          ) : (
            <Button
              variant="subtle"
              leftSection={<IconArrowLeft size={16} />}
              onClick={() => goBack("permissions")}
            >
              Back
            </Button>
          )}
          <Button
            disabled={!canProceedStep3}
            onClick={() => goNext("permissions")}
          >
            Continue
          </Button>
        </Group>
      </Stack>
    </Card>
  );

  const validationStep = (
    <Stack gap="lg">
      <Card withBorder radius="lg" padding="lg">
        <Stack gap="md">
          <Title order={3} size="h4">
            Review Permissions
          </Title>

          <Group justify="space-between" align="center">
            <Group gap="md">
              <BrandMark brand={selectedToolInfo.id} size={40} />
              <Stack gap={2}>
                <Text fw={600} size="md">
                  {selectedToolInfo.name}
                </Text>
                <Text size="xs" c="dimmed">
                  {selectedToolInfo.description}
                </Text>
              </Stack>
            </Group>
            <Badge variant="light" color={changesPolicy === "block" ? "gray" : "teal"}>
              Policy: {changesPolicy.toUpperCase()}
            </Badge>
          </Group>

          <Group gap="xs">
            <Badge size="xs" variant="outline">
              Reach: {reach === "all" ? "All resources" : "Scoped"}
            </Badge>
            {reach === "these" && (
              <Badge size="xs" variant="default">
                {resourceIdsInput}
              </Badge>
            )}
          </Group>
        </Stack>
      </Card>

      {live ? (
        <>
          <EnforcementNotice />
          <Text size="sm" c="dimmed">
            Upmo does not test the connection.
          </Text>
        </>
      ) : (
        <Card withBorder radius="lg" padding="lg">
          <Stack gap="md">
            <div>
              <Text fw={600} size="sm">
                Connection Verification
              </Text>
              <Text size="xs" c="dimmed">
                Verify connectivity and credentials with {selectedToolInfo.name} before saving.
              </Text>
            </div>

            <TestConnectionPanel
              state={testState}
              onTest={runTestConnection}
              latencyMs={testResult?.latency_ms}
              error={testResult?.ok === false ? testErrorMessage : undefined}
            />
          </Stack>
        </Card>
      )}

      <Group justify="space-between" mt="md">
        <Button
          variant="subtle"
          leftSection={<IconArrowLeft size={16} />}
          onClick={() => goBack("review")}
        >
          Back
        </Button>
        <Group gap="xs">
          <Button component={Link} to="/connectors" variant="subtle">
            Cancel
          </Button>
          <Button
            type="button"
            disabled={!canSubmit}
            loading={saveMutation.isPending}
            onClick={() => saveMutation.mutate()}
          >
            {mode === "create" ? "Connect tool" : "Save permissions"}
          </Button>
        </Group>
      </Group>

      {!live && !canSubmit && (
        <Text size="xs" c="dimmed" ta="right">
          {testResult?.ok !== true
            ? "You must run a passing connection test before connecting this tool."
            : ""}
        </Text>
      )}
    </Stack>
  );

  const wizardSteps = {
    tool: { label: "Tool", description: "Select service", disabled: mode === "edit", content: toolStep },
    auth: { label: "Authentication", description: "Credentials & URL", content: authStep },
    permissions: { label: "Permissions", description: "Scope & changes", content: permissionsStep },
    review: live
      ? { label: "Review", description: "Check and save", content: validationStep }
      : { label: "Validation", description: "Test connection", content: validationStep },
  };

  return (
    <Stack gap="xl" className="identity-page" w="100%">
      <Group justify="space-between" align="flex-start" wrap="nowrap">
        <Stack gap={4}>
          <Title order={1}>
            {mode === "create" ? "Connect a tool" : `Edit ${selectedToolInfo.name} permissions`}
          </Title>
          <Text c="dimmed" size="sm">
            {mode === "create"
              ? live
                ? "Link tools, APIs, and MCP servers, and choose what agents may do with them."
                : "Link tools, APIs, and MCP servers. Authenticate, define boundaries, and verify the connection."
              : "Control what resources agents can access and how changes are authorized."}
          </Text>
        </Stack>
      </Group>

      {submitError ? (
        <StatusAlert tone="critical" title="Error">
          {submitError}
        </StatusAlert>
      ) : null}

      <ConnectWizard
        active={activeStep}
        onStepChange={setActiveStep}
        steps={stepKeys.map((key) => wizardSteps[key])}
      />
    </Stack>
  );
}

export function ConnectorFormPage({ mode }: ConnectorFormPageProps) {
  const api = useApi();
  const { connectorId } = useParams({ strict: false }) as { connectorId?: string };

  const live = api.live;
  const grantsQuery = useQuery({
    queryKey: live ? ["connectors-live"] : connectorsQueryKey(),
    queryFn: () => (live ? liveGrants() : api.connectors.list()),
    // The form starts from the grant it reads, so a wizard opened later never starts from an old one.
    gcTime: 0,
  });

  const grants = grantsQuery.data ?? [];
  const existing = mode === "edit" ? grants.find((g) => g.connector === connectorId) : undefined;
  const connectorsOff = useMemberSwitchOff("allow_member_connectors");

  // Wait for the grants in both modes, so a live brain never paints the stub wizard first.
  if (grantsQuery.isPending) {
    return (
      <Stack gap="md" className="identity-page">
        <Title order={1}>Loading connector...</Title>
      </Stack>
    );
  }

  if (grantsQuery.isError) {
    return (
      <Stack gap="md" className="identity-page">
        <Title order={1}>{mode === "edit" ? "Edit connector" : "Connect a tool"}</Title>
        <Group gap="xs">
          <Text role="alert" c="red">
            {grantsQuery.error.message}
          </Text>
          <Button type="button" variant="default" size="xs" onClick={() => void grantsQuery.refetch()}>
            Retry
          </Button>
        </Group>
      </Stack>
    );
  }

  if (connectorsOff) {
    return (
      <Stack gap="md" className="identity-page">
        <Title order={1}>{mode === "edit" ? "Edit connector" : "Connect a tool"}</Title>
        <StatusAlert tone="attention">{memberConnectorsOffCopy}</StatusAlert>
        <div>
          <Button component={Link} to="/connectors" variant="default">
            Back to Connectors
          </Button>
        </div>
      </Stack>
    );
  }

  if (mode === "edit" && !existing) {
    return (
      <Stack gap="md" className="identity-page">
        <Title order={1}>Connector not found</Title>
        <Text c="dimmed">The requested connector configuration could not be located.</Text>
        <div>
          <Button component={Link} to="/connectors" variant="default">
            Back to Connectors
          </Button>
        </div>
      </Stack>
    );
  }

  if (mode === "edit" && existing?.scope === "global") {
    return (
      <Stack gap="md" className="identity-page">
        <Title order={1}>Global connector</Title>
        <Text c="dimmed">This connector is shared by the workspace. Its permissions are read only here.</Text>
        <div>
          <Button component={Link} to="/connectors" variant="default">
            Back to Connectors
          </Button>
        </div>
      </Stack>
    );
  }

  return (
    <ConnectorForm
      key={existing?.connector ?? "create"}
      mode={mode}
      existing={existing}
      grants={grants}
      live={live}
    />
  );
}

export function NewConnectorPage() {
  return <ConnectorFormPage mode="create" />;
}

export function EditConnectorPage() {
  return <ConnectorFormPage mode="edit" />;
}
