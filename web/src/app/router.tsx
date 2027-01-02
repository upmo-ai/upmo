import { useState } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import {
  Outlet,
  createBrowserHistory,
  createRootRouteWithContext,
  createRoute,
  createRouter,
  redirect,
  useRouter,
  type RouterHistory,
} from "@tanstack/react-router";
import { LoadError } from "@upmo-ai/components";

import { BrainError, sessionQueryKey, useApi, type ApiClient } from "./api";
import { canAccessAdminPath, firstAdminPath, sampleAdminPermissions } from "../features/identity/rules";
import { MembersPage, choicesFor } from "../features/identity/members";
import { RolesPage } from "../features/identity/roles";
import { TeamsPage } from "../features/identity/teams";
import { SecurityPage } from "../features/identity/security";
import { TokensPage } from "../features/identity/tokens";
import { AdminSettingsLayout } from "../features/settings/settings";
import { AuditLogPage } from "../features/settings/audit-log";
import { WorkspaceSettingsPage } from "../features/settings/workspace-settings";
import { ConnectorsPage } from "../features/connectors/connectors";
import { EditConnectorPage, NewConnectorPage } from "../features/connectors/connector-form";
import { AgentsPage } from "../features/agents/agents";
import { ProvidersPage } from "../features/providers/providers";
import { EditProviderPage, NewProviderPage } from "../features/providers/provider-form";
import { OpenRouterCallbackPage } from "../features/providers/openrouter-callback";
import { ProviderPricesPage } from "../features/providers/prices";
import { TaskPage, TasksPage } from "../features/tasks/tasks";
import { ClipPage, rememberSignInReturn } from "../features/knowledge/clip";
import { KnowledgeFolderPage } from "../features/knowledge/folder";
import { KnowledgePage } from "../features/knowledge/knowledge";
import { ModelsPage } from "../features/models/models";
import { EditRoutePage, NewRoutePage } from "../features/models/route-form";
import { PersonalizationPage } from "../features/memory/memory";
import { UsagePage } from "../features/usage/usage";
import { validateUsageSearch } from "../features/usage/range";
import { PrivacyPage, TermsPage } from "./legal";
import { LinkPage } from "./link";
import { SignInPage } from "./sign-in";
import { showRedirectNotice } from "./redirect-notice";
import { Shell, adminRolesQuery, membersQuery, signedInRow } from "./shell";
import { AutomationsPage, ChatPage, HomePage } from "./pages";

export interface RouterContext {
  queryClient: QueryClient;
  api: ApiClient;
}

const rootRoute = createRootRouteWithContext<RouterContext>()({
  component: () => <Outlet />,
});

const signInRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/login",
  component: SignInPage,
});

const linkRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/login/link",
  component: LinkPage,
});

const termsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/terms",
  component: TermsPage,
});

const privacyRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/privacy",
  component: PrivacyPage,
});

/** The session read failed for a reason other than a sign-out. Try again reads it again. */
function SessionErrorPage() {
  const router = useRouter();
  const queryClient = useQueryClient();
  const api = useApi();
  const [retrying, setRetrying] = useState(false);
  const retry = async () => {
    if (retrying) return;
    setRetrying(true);
    try {
      // Read first: invalidate alone sets the match pending and unmounts this page for the network wait.
      await queryClient.fetchQuery({ queryKey: sessionQueryKey(), queryFn: () => api.session.get() });
      await router.invalidate();
    } catch {
      // A failed read stays on this page; a 401 goes to /login through the QueryCache onError.
    } finally {
      setRetrying(false);
    }
  };
  return (
    <main id="content" className="sign-in">
      <div className="sign-in-actions">
        <LoadError onRetry={() => void retry()} retrying={retrying}>
          Upmo can't reach the server.
        </LoadError>
      </div>
    </main>
  );
}

const shellRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: "shell",
  beforeLoad: async ({ context, location }) => {
    try {
      await context.queryClient.ensureQueryData({
        queryKey: sessionQueryKey(),
        queryFn: () => context.api.session.get(),
      });
    } catch (err) {
      if (
        (err instanceof BrainError && err.status === 401 && err.error === "unauthorized") ||
        (err && typeof err === "object" && (err as { status?: unknown }).status === 401 && (err as { error?: unknown }).error === "unauthorized")
      ) {
        rememberSignInReturn(location.pathname + location.searchStr);
        throw redirect({ to: "/login" });
      }
      throw err;
    }
  },
  errorComponent: SessionErrorPage,
  component: Shell,
});

const homeRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/",
  component: HomePage,
});

const chatRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/chat",
  component: ChatPage,
});

const tasksRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/tasks",
  component: () => <Outlet />,
});

const tasksIndexRoute = createRoute({
  getParentRoute: () => tasksRoute,
  path: "/",
  component: TasksPage,
});

const taskRoute = createRoute({
  getParentRoute: () => tasksRoute,
  path: "$taskId",
  component: TaskPage,
});

const automationsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/automations",
  component: AutomationsPage,
});

const agentsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/agents",
  component: AgentsPage,
});

const knowledgeRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/knowledge",
  component: () => <Outlet />,
});

const knowledgeIndexRoute = createRoute({
  getParentRoute: () => knowledgeRoute,
  path: "/",
  component: KnowledgePage,
});

const knowledgeFolderRoute = createRoute({
  getParentRoute: () => knowledgeRoute,
  path: "$folderId",
  component: KnowledgeFolderPage,
});

const clipRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/clip",
  component: ClipPage,
});

const usageRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/usage",
  validateSearch: validateUsageSearch,
  component: UsagePage,
});

const connectorsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/connectors",
  component: () => <Outlet />,
});

const connectorsIndexRoute = createRoute({
  getParentRoute: () => connectorsRoute,
  path: "/",
  component: ConnectorsPage,
});

const newConnectorRoute = createRoute({
  getParentRoute: () => connectorsRoute,
  path: "new",
  component: NewConnectorPage,
});

const editConnectorRoute = createRoute({
  getParentRoute: () => connectorsRoute,
  path: "$connectorId/edit",
  component: EditConnectorPage,
});

// The providers pages live under settings. The old addresses still open them.
const legacyProvidersRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/providers",
  beforeLoad: () => {
    throw redirect({ to: "/settings/providers" });
  },
});

const legacyNewProviderRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/providers/new",
  beforeLoad: () => {
    throw redirect({ to: "/settings/providers/new" });
  },
});

const legacyEditProviderRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/providers/$providerId/edit",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/settings/providers/$providerId/edit", params });
  },
});

const personalizationRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/personalization",
  component: PersonalizationPage,
});

const legacyPersonalisationRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/personalisation",
  beforeLoad: () => {
    throw redirect({ to: "/personalization" });
  },
});

const securityRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/security",
  component: SecurityPage,
});

const tokensRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/tokens",
  component: TokensPage,
});

const settingsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/settings",
  component: () => <Outlet />,
});

const settingsIndexRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "/",
  beforeLoad: () => {
    throw redirect({ to: "/security" });
  },
});

const settingsPersonalizationRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "personalization",
  beforeLoad: () => {
    throw redirect({ to: "/personalization" });
  },
});

const settingsPersonalisationUKRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "personalisation",
  beforeLoad: () => {
    throw redirect({ to: "/personalization" });
  },
});

const settingsTokensRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "tokens",
  beforeLoad: () => {
    throw redirect({ to: "/tokens" });
  },
});

const settingsConnectorsRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "connectors",
  beforeLoad: () => {
    throw redirect({ to: "/connectors" });
  },
});

const providersRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "providers",
  component: () => <Outlet />,
});

const providersIndexRoute = createRoute({
  getParentRoute: () => providersRoute,
  path: "/",
  component: ProvidersPage,
});

const newProviderRoute = createRoute({
  getParentRoute: () => providersRoute,
  path: "new",
  component: NewProviderPage,
});

const openRouterCallbackRoute = createRoute({
  getParentRoute: () => providersRoute,
  path: "openrouter/callback",
  component: OpenRouterCallbackPage,
});

const editProviderRoute = createRoute({
  getParentRoute: () => providersRoute,
  path: "$providerId/edit",
  component: EditProviderPage,
});

const providerPricesRoute = createRoute({
  getParentRoute: () => providersRoute,
  path: "$providerId/prices",
  component: ProviderPricesPage,
});

const settingsModelsRoute = createRoute({
  getParentRoute: () => settingsRoute,
  path: "models",
  component: () => <Outlet />,
});

const modelsIndexRoute = createRoute({
  getParentRoute: () => settingsModelsRoute,
  path: "/",
  component: ModelsPage,
});

const newRouteRoute = createRoute({
  getParentRoute: () => settingsModelsRoute,
  path: "routes/new",
  component: NewRoutePage,
});

const editRouteRoute = createRoute({
  getParentRoute: () => settingsModelsRoute,
  path: "routes/$routeId/edit",
  component: EditRoutePage,
});

const adminRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/admin",
  // Each admin page opens by its own permission (ADMIN_PERMISSIONS). On a live
  // brain the person's role in GET /api/roles decides; a failed read or a missing row is sent Home
  // without the notice, where the shell shows the error and Try again.
  beforeLoad: async ({ context, location }) => {
    const { api, queryClient } = context;
    const session = await queryClient.ensureQueryData({
      queryKey: sessionQueryKey(),
      queryFn: () => api.session.get(),
    });
    let held = sampleAdminPermissions(session.view);
    if (api.live) {
      // A cached list from before a failed read does not count.
      const read = <T,>(query: { queryKey: readonly unknown[]; queryFn: () => Promise<T> }) =>
        queryClient.getQueryState(query.queryKey)?.status === "error"
          ? Promise.resolve(undefined)
          : queryClient.ensureQueryData(query).catch(() => undefined);
      const [members, roles] = await Promise.all([read(membersQuery(api)), read(adminRolesQuery())]);
      const row = signedInRow(members, session.memberId);
      if (row === null || roles === undefined) throw redirect({ to: "/" });
      held = choicesFor(row.roleId, roles);
    }
    const path = location.pathname.replace(/\/$/, "");
    if (path === "/admin") {
      const first = firstAdminPath(held);
      if (first) throw redirect({ to: first });
    } else if (canAccessAdminPath(held, path)) {
      return;
    }
    showRedirectNotice(queryClient);
    throw redirect({ to: "/" });
  },
  component: AdminSettingsLayout,
});

const adminIndexRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: "/",
});

const adminMembersRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: "members",
  component: MembersPage,
});

const adminTeamsRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: "teams",
  component: TeamsPage,
});

const adminRolesRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: "roles",
  component: RolesPage,
});

const adminWorkspaceRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: "workspace",
  component: WorkspaceSettingsPage,
});

const adminAuditRoute = createRoute({
  getParentRoute: () => adminRoute,
  path: "audit",
  component: AuditLogPage,
});

const routeTree = rootRoute.addChildren([
  signInRoute,
  linkRoute,
  termsRoute,
  privacyRoute,
  shellRoute.addChildren([
    homeRoute,
    chatRoute,
    tasksRoute.addChildren([tasksIndexRoute, taskRoute]),
    automationsRoute,
    agentsRoute,
    knowledgeRoute.addChildren([knowledgeIndexRoute, knowledgeFolderRoute]),
    clipRoute,
    usageRoute,
    connectorsRoute.addChildren([
      connectorsIndexRoute,
      newConnectorRoute,
      editConnectorRoute,
    ]),
    legacyProvidersRoute,
    legacyNewProviderRoute,
    legacyEditProviderRoute,
    personalizationRoute,
    legacyPersonalisationRoute,
    securityRoute,
    tokensRoute,
    settingsRoute.addChildren([
      settingsIndexRoute,
      settingsPersonalizationRoute,
      settingsPersonalisationUKRoute,
      settingsTokensRoute,
      settingsConnectorsRoute,
      providersRoute.addChildren([
        providersIndexRoute,
        newProviderRoute,
        openRouterCallbackRoute,
        editProviderRoute,
        providerPricesRoute,
      ]),
      settingsModelsRoute.addChildren([modelsIndexRoute, newRouteRoute, editRouteRoute]),
    ]),
    adminRoute.addChildren([
      adminIndexRoute,
      adminMembersRoute,
      adminTeamsRoute,
      adminRolesRoute,
      adminWorkspaceRoute,
      adminAuditRoute,
    ]),
  ]),
]);

export function createAppRouter(history?: RouterHistory, context?: RouterContext) {
  return createRouter({
    routeTree,
    history: history ?? createBrowserHistory(),
    context: context ?? {
      queryClient: undefined as unknown as QueryClient,
      api: undefined as unknown as ApiClient,
    },
  });
}

export type { RouterHistory };

declare module "@tanstack/react-router" {
  interface Register {
    router: ReturnType<typeof createAppRouter>;
  }
}
