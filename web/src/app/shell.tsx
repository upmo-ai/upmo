import { Group, Text, UnstyledButton, useMantineTheme } from "@mantine/core";
import { useMediaQuery } from "@mantine/hooks";
import { useMutationState, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, Outlet, useNavigate, useRouterState } from "@tanstack/react-router";
import { useCallback, useEffect, useState } from "react";
import {
  IconKey,
  IconLogout,
  IconMoon,
  IconPlug,
  IconRoute,
  IconSelector,
  IconServer,
  IconShieldCheck,
  IconSparkles,
  IconSun,
} from "@tabler/icons-react";
import {
  AppFrame,
  Breadcrumbs,
  Button,
  Icon,
  IconButton,
  Menu,
  NavItem,
  NavSection,
  SideNav,
  StatusAlert,
  Toaster,
  Wordmark,
  useAppFrame,
  useUpmoTheme,
  type BreadcrumbItem,
  type Toast,
} from "@upmo-ai/components";

import { AccountStreamProvider } from "./account-stream";
import { membersQueryKey, sessionQueryKey, useApi, type ApiClient } from "./api";
import { choicesFor, liveJSON, type LiveRole } from "../features/identity/members";
import { PasskeyOffer } from "../features/identity/passkey-offer";
import { adminPathsFor, sampleAdminPermissions } from "../features/identity/rules";
import type { Member } from "../features/identity/types";
import { beginSignOut, clearSignInReturn, endSignOut } from "../features/knowledge/clip";
import { NotificationsBell } from "../features/notifications/bell";
import { TasksLiveness } from "../features/tasks/liveness";
import { adminSections, settingsSections } from "../features/settings/settings";
import { WorkspaceName, workspaceName } from "../features/workspaces/workspace";
import { ThemeSwitch, useThemeChoice } from "../theme";
import { ShellIcon } from "../ui/icons";
import { CommandLauncher } from "./command-launcher";
import { fillsMain } from "./layout";
import { PasswordConfirm } from "./password-confirm";
import { endThisSession } from "./passkeys";
import { redirectNotice, useRedirectNotice } from "./redirect-notice";

import "./shell.css";

const primary = [
  { to: "/", label: "Home", concept: "nav.home" },
  { to: "/chat", label: "Chat", concept: "nav.chats" },
  { to: "/tasks", label: "Tasks", concept: "nav.tasks" },
  { to: "/automations", label: "Automations", concept: "nav.automations" },
  { to: "/agents", label: "Agents", concept: "nav.agents" },
  { to: "/knowledge", label: "Knowledge", concept: "nav.knowledge" },
  { to: "/usage", label: "Usage", concept: "nav.usage" },
] as const;

const workspaceItems = [
  {
    to: "/settings/providers",
    label: "Providers",
    icon: <IconServer size={16} stroke={1.75} aria-hidden="true" />,
  },
  {
    to: "/connectors",
    label: "Connectors",
    icon: <IconPlug size={16} stroke={1.75} aria-hidden="true" />,
  },
];

const managementSubItems = [
  { to: "/admin/members", label: "Members" },
  { to: "/admin/teams", label: "Teams" },
  { to: "/admin/roles", label: "Roles" },
  { to: "/admin/workspace", label: "Workspace" },
  { to: "/admin/audit", label: "Audit log" },
] as const;

/** The workspace name, a string. The Workspace page keeps the full settings under its own key. */
export const WORKSPACE_KEY = ["workspace"] as const;

/** The members read the shell and the /admin guard share, so one GET /api/members serves both. */
export function membersQuery(api: ApiClient) {
  return {
    queryKey: membersQueryKey(),
    queryFn: () => (api.members?.list ? api.members.list() : Promise.resolve<Member[]>([])),
  };
}

/** The roles read the shell and the /admin guard share: the person's role names their admin permissions. */
export function adminRolesQuery() {
  return { queryKey: ["admin-roles"] as const, queryFn: () => liveJSON<LiveRole[]>("/api/roles") };
}

/** On a live brain, the signed-in person's row. Null when it is missing or names no role: a failed members read. */
export function signedInRow(members: Member[] | undefined, memberId: string | undefined): Member | null {
  const row = members?.find((member) => member.id === memberId);
  return row?.roleName ? row : null;
}

function isCurrent(pathname: string, to: string) {
  if (to === "/") return pathname === "/";
  if (to === "/connectors") {
    return pathname === "/connectors" || pathname.startsWith("/connectors/");
  }
  if (to === "/settings/providers" || to === "/settings/models") {
    return pathname === to || pathname.startsWith(`${to}/`);
  }
  if (to === "/admin" || to === "/tasks" || to === "/knowledge") {
    return pathname === to || pathname.startsWith(`${to}/`);
  }
  return pathname === to;
}

function underAdmin(pathname: string) {
  return isCurrent(pathname, "/admin");
}

function isManagementCurrent(pathname: string, to: string) {
  return isCurrent(pathname, to) || (to === "/admin/members" && pathname === "/admin");
}

function crumb(label: string, to: string): BreadcrumbItem {
  return { label, component: Link, linkProps: { to } };
}

function shellCrumbs(pathname: string, adminHome: string): BreadcrumbItem[] {
  if (pathname === "/connectors") {
    return [crumb("Workspace", "/connectors"), { label: "Connectors" }];
  }

  if (pathname === "/connectors/new") {
    return [crumb("Workspace", "/connectors"), crumb("Connectors", "/connectors"), { label: "Connect tool" }];
  }

  if (pathname.startsWith("/connectors/") && pathname.endsWith("/edit")) {
    return [
      crumb("Workspace", "/connectors"),
      crumb("Connectors", "/connectors"),
      { label: "Edit permissions" },
    ];
  }

  if (pathname === "/settings/models") {
    return [crumb("Workspace", "/settings/models"), { label: "Models and routes" }];
  }

  if (pathname === "/settings/models/routes/new") {
    return [crumb("Workspace", "/settings/models"), crumb("Models and routes", "/settings/models"), { label: "New route" }];
  }

  if (pathname.startsWith("/settings/models/routes/") && pathname.endsWith("/edit")) {
    return [crumb("Workspace", "/settings/models"), crumb("Models and routes", "/settings/models"), { label: "Edit route" }];
  }

  if (pathname === "/settings/providers") {
    return [crumb("Workspace", "/settings/providers"), { label: "Providers" }];
  }

  if (pathname === "/settings/providers/new") {
    return [
      crumb("Workspace", "/settings/providers"),
      crumb("Providers", "/settings/providers"),
      { label: "Connect provider" },
    ];
  }

  if (pathname.startsWith("/settings/providers/") && pathname.endsWith("/edit")) {
    return [
      crumb("Workspace", "/settings/providers"),
      crumb("Providers", "/settings/providers"),
      { label: "Edit provider" },
    ];
  }

  if (pathname.startsWith("/settings/providers/") && pathname.endsWith("/prices")) {
    return [crumb("Workspace", "/settings/providers"), crumb("Providers", "/settings/providers"), { label: "Prices" }];
  }

  if (pathname.startsWith("/knowledge/")) {
    return [crumb("Knowledge", "/knowledge"), { label: "Folder" }];
  }

  const adminSection = adminSections.find(
    (item) => item.to === pathname || (item.to === "/admin/members" && pathname === "/admin"),
  );
  if (adminSection) {
    return [crumb("Management", adminHome), { label: adminSection.label }];
  }

  const personalSection = settingsSections.find((item) => item.to === pathname);
  if (personalSection) {
    return [{ label: personalSection.label }];
  }

  const label =
    primary.find((item) => item.to === pathname)?.label ??
    (pathname.startsWith("/tasks/")
      ? "Tasks"
      : pathname === "/admin"
        ? "Management"
        : "");

  return [{ label }];
}

type ShellUser = {
  name: string;
  initials: string;
  roleName: string;
  /** The admin pages the person may open; none hides Management. */
  adminPaths: string[];
  avatarUrl?: string | null;
};

function ShellHeader({ workspace }: { workspace: string }) {
  const { rail, closeDrawer } = useAppFrame();
  return (
    <>
      <Link to="/" className="wordmark-link" aria-label="Upmo" onClick={closeDrawer}>
        <Wordmark decorative compact={rail} height={rail ? 22 : 20} />
      </Link>
      {rail ? null : <WorkspaceName name={workspace} />}
    </>
  );
}

function ShellNavigation({
  pathname,
  adminPaths,
}: {
  pathname: string;
  adminPaths: string[];
}) {
  const { rail } = useAppFrame();
  const inAdmin = underAdmin(pathname);
  const [managementOpened, setManagementOpened] = useState(inAdmin);
  const [wasInAdmin, setWasInAdmin] = useState(inAdmin);

  if (inAdmin !== wasInAdmin) {
    setWasInAdmin(inAdmin);
    if (inAdmin) setManagementOpened(true);
  }

  return (
    <SideNav label="Main">
      <NavSection>
        {primary.map((item) => (
          <NavItem
            key={item.to}
            label={item.label}
            icon={<ShellIcon concept={item.concept} size={16} />}
            component={Link}
            linkProps={{ to: item.to }}
            active={isCurrent(pathname, item.to)}
          />
        ))}
      </NavSection>
      <NavSection label="Workspace">
        {workspaceItems.map((item) => (
          <NavItem
            key={item.to}
            label={item.label}
            icon={item.icon}
            component={Link}
            linkProps={{ to: item.to }}
            active={isCurrent(pathname, item.to)}
          />
        ))}
        <NavItem
          label="Models and routes"
          icon={<IconRoute size={16} stroke={1.75} aria-hidden="true" />}
          component={Link}
          linkProps={{ to: "/settings/models" }}
          active={isCurrent(pathname, "/settings/models")}
        />
      </NavSection>
      {adminPaths.length > 0 ? (
        <NavSection>
          <NavItem
            label="Management"
            icon={<ShellIcon concept="nav.settings" size={16} />}
            active={inAdmin && (rail || !managementOpened)}
            opened={managementOpened}
            onOpenedChange={setManagementOpened}
          >
            {managementSubItems.filter((item) => adminPaths.includes(item.to)).map((item) => (
              <NavItem
                key={item.to}
                label={item.label}
                component={Link}
                linkProps={{ to: item.to }}
                active={isManagementCurrent(pathname, item.to)}
              />
            ))}
          </NavItem>
        </NavSection>
      ) : null}
    </SideNav>
  );
}

function ShellTopBar({ pathname, adminPaths }: { pathname: string; adminPaths: string[] }) {
  return (
    <div className="shell-top-bar">
      <div className="shell-top-bar-start">
        <Breadcrumbs items={shellCrumbs(pathname, adminPaths[0] ?? "/admin/members")} />
      </div>
      <CommandLauncher adminPaths={adminPaths} />
      <div className="shell-top-bar-end">
        <TasksLiveness />
        <NotificationsBell />
      </div>
    </div>
  );
}

/** A failed live read: the shell stays, and Retry reads it again. */
function ReadError({ message, onRetry }: { message: string; onRetry: () => void }) {
  const [dismissed, setDismissed] = useState(false);
  if (dismissed) return null;
  return (
    <StatusAlert
      tone="critical"
      className="shell-message"
      onDismiss={() => setDismissed(true)}
    >
      <Group justify="space-between" align="center" gap="sm" wrap="nowrap">
        <span>{message}</span>
        <IconButton aria-label="Retry" variant="subtle" size={28} onClick={onRetry}>
          <Icon concept="action.retry" size={16} />
        </IconButton>
      </Group>
    </StatusAlert>
  );
}

function ShellFooter({ user, workspace, onLogout }: { user: ShellUser; workspace: string; onLogout: () => void }) {
  const { rail, closeDrawer } = useAppFrame();
  const { setChoice } = useThemeChoice();
  const resolvedTheme = useUpmoTheme();
  const [failedAvatarUrl, setFailedAvatarUrl] = useState<string | null>(null);
  const showAvatar = Boolean(user.avatarUrl) && failedAvatarUrl !== user.avatarUrl;
  const summary = [user.roleName, workspace].filter(Boolean).join(" · ");

  const renderAvatar = () => (
    <span className="shell-avatar" aria-hidden="true">
      {showAvatar ? (
        <img
          className="shell-avatar-img"
          src={user.avatarUrl!}
          alt=""
          onError={() => setFailedAvatarUrl(user.avatarUrl ?? null)}
        />
      ) : (
        user.initials
      )}
    </span>
  );

  const account = (
    <Menu
      position={rail ? "right-end" : "top-start"}
      offset={8}
      shadow="md"
      width={240}
      withinPortal
      transitionProps={{ duration: 0 }}
    >
      <Menu.Target>
        <UnstyledButton
          className="shell-user-card"
          data-rail={rail || undefined}
          aria-label={`User account: ${user.name}`}
        >
          {renderAvatar()}
          {rail ? null : (
            <>
              <div className="shell-user-info">
                <span className="shell-user-name" title={user.name}>
                  {user.name}
                </span>
                <span className="shell-user-desc" title={summary}>
                  {summary}
                </span>
              </div>
              <IconSelector size={14} stroke={1.75} className="shell-user-chevron" aria-hidden="true" />
            </>
          )}
        </UnstyledButton>
      </Menu.Target>

      <Menu.Dropdown className="shell-user-dropdown">
        <div className="shell-user-dropdown-header">
          {renderAvatar()}
          <div className="shell-user-info">
            <span className="shell-user-name" title={user.name}>
              {user.name}
            </span>
            <span className="shell-user-desc" title={summary}>
              {summary}
            </span>
          </div>
        </div>
        <Menu.Divider />
        <Menu.Item
          component={Link}
          to="/personalization"
          leftSection={<IconSparkles size={16} stroke={1.75} aria-hidden="true" />}
          onClick={closeDrawer}
        >
          Personalization
        </Menu.Item>
        <Menu.Item
          component={Link}
          to="/security"
          leftSection={<IconShieldCheck size={16} stroke={1.75} aria-hidden="true" />}
          onClick={closeDrawer}
        >
          Security
        </Menu.Item>
        <Menu.Item
          component={Link}
          to="/tokens"
          leftSection={<IconKey size={16} stroke={1.75} aria-hidden="true" />}
          onClick={closeDrawer}
        >
          API tokens
        </Menu.Item>
        <Menu.Divider />
        <Menu.Item
          color="red"
          className="shell-menu-logout"
          leftSection={<IconLogout size={16} stroke={1.75} aria-hidden="true" />}
          onClick={() => {
            closeDrawer();
            onLogout();
          }}
        >
          Log out
        </Menu.Item>
      </Menu.Dropdown>
    </Menu>
  );

  if (rail) {
    return (
      <>
        <IconButton
          aria-label="Toggle color scheme"
          size="lg"
          tooltipPosition="right"
          onClick={() => setChoice(resolvedTheme === "dark" ? "light" : "dark")}
        >
          {resolvedTheme === "dark" ? (
            <IconSun size={16} stroke={1.75} aria-hidden="true" />
          ) : (
            <IconMoon size={16} stroke={1.75} aria-hidden="true" />
          )}
        </IconButton>
        {account}
      </>
    );
  }

  return (
    <>
      {account}
      <ThemeSwitch />
      <Text size="xs" ta="center" c="dimmed" ff="monospace">
        {(import.meta.env.VITE_VERSION as string | undefined)?.trim() || "dev"}
      </Text>
    </>
  );
}

type WriteMeta = { shown?: boolean; done?: string | ((data: unknown, variables: unknown) => string | null) };

/**
 * The result of each write: a positive toast for a success that names a message
 * in meta.done, a critical one for a failure the page does not show itself
 * (meta.shown). A closed toast takes its mutation out of the cache, so it never comes back.
 */
export function ActionMessages() {
  const queryClient = useQueryClient();
  const toasts = useMutationState({
    filters: { predicate: (mutation) => mutation.state.status === "success" || mutation.state.status === "error" },
    select: (mutation): Toast | null => {
      const meta = mutation.options.meta as WriteMeta | undefined;
      const { status, error, data, variables } = mutation.state;
      const id = String(mutation.mutationId);
      if (status === "error") {
        if (meta?.shown || !error) return null;
        return { id, tone: "critical", message: error instanceof Error ? error.message : String(error) };
      }
      const done = typeof meta?.done === "function" ? meta.done(data, variables) : meta?.done;
      return done ? { id, tone: "positive", message: done } : null;
    },
  }).filter((toast) => toast !== null);
  const dismiss = (id: string) => {
    const cache = queryClient.getMutationCache();
    const mutation = cache.getAll().find((item) => String(item.mutationId) === id);
    if (mutation) cache.remove(mutation);
  };
  return <Toaster toasts={toasts} onDismiss={dismiss} />;
}

export function Shell() {
  const api = useApi();
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const pathname = useRouterState({ select: (state) => state.location.pathname });
  const [collapsed, setCollapsed] = useState(false);
  const [drawerOpened, setDrawerOpened] = useState(false);
  const [loggingOut, setLoggingOut] = useState(false);
  const [logoutError, setLogoutError] = useState(false);

  // Live, the app is left only once the brain confirms the session ended; the sample has no session to end.
  const logOut = async () => {
    setLoggingOut(true);
    try {
      if (api.live) {
        beginSignOut();
        await endThisSession();
      }
    } catch {
      endSignOut();
      setLogoutError(true);
      setLoggingOut(false);
      return;
    }
    try {
      await queryClient.cancelQueries();
      await navigate({ to: "/login" });
      queryClient.clear();
      clearSignInReturn();
    } finally {
      endSignOut();
    }
  };

  const fillMain = fillsMain(pathname);

  const theme = useMantineTheme();
  const wide = useMediaQuery(`(min-width: ${theme.breakpoints.md})`, true, {
    getInitialValueInEffect: false,
  });

  // Ctrl+B collapses the rail from md and toggles the navigation drawer below it.
  const toggleSidebar = useCallback(() => {
    if (wide) setCollapsed((val) => !val);
    else setDrawerOpened((val) => !val);
  }, [wide]);

  // A route change closes the drawer, whether or not a nav item was clicked.
  const [drawerPath, setDrawerPath] = useState(pathname);
  if (drawerPath !== pathname) {
    setDrawerPath(pathname);
    setDrawerOpened(false);
  }

  const session = useQuery({
    queryKey: sessionQueryKey(),
    queryFn: () => api.session.get(),
  });
  const members = useQuery(membersQuery(api));
  const roles = useQuery({ ...adminRolesQuery(), enabled: api.live });
  const workspace = useQuery({
    queryKey: WORKSPACE_KEY,
    queryFn: () => api.workspaceName(),
    enabled: api.live,
  });
  const memberId = session.data?.memberId;
  // Live, the role comes from the member row and never from session.view. A failed
  // read drops what it cached: no role name, no Management, no workspace name.
  const liveRow = members.isError ? null : signedInRow(members.data, memberId);
  const membersFailed = api.live && (members.isError || (members.isSuccess && liveRow === null));
  const currentMember = api.live ? liveRow : members.data?.find((m) => m.id === memberId);
  const userName = currentMember?.name ?? "You";
  const stubRole = session.data?.view ?? currentMember?.role ?? "owner";
  const workspaceLabel = api.live ? (workspace.isError ? "" : (workspace.data ?? "")) : workspaceName;
  // Live, the role's permissions in GET /api/roles open each admin page; a failed read opens none.
  const held = !api.live
    ? sampleAdminPermissions(stubRole)
    : workspace.isError || roles.isError || liveRow === null
      ? []
      : choicesFor(liveRow.roleId, roles.data ?? []);
  const [denied, dismissDenied] = useRedirectNotice();
  const user: ShellUser = {
    name: userName,
    initials:
      userName
        .split(" ")
        .map((w) => w[0])
        .filter(Boolean)
        .join("")
        .slice(0, 2)
        .toUpperCase() || "U",
    roleName: api.live ? (liveRow?.roleName ?? "") : stubRole.charAt(0).toUpperCase() + stubRole.slice(1),
    adminPaths: adminPathsFor(held),
    avatarUrl: session.data?.avatarUrl ?? currentMember?.avatarUrl ?? null,
  };

  useEffect(() => {
    const handleKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "b") {
        event.preventDefault();
        toggleSidebar();
      }
    };
    window.addEventListener("keydown", handleKeyDown);
    return () => window.removeEventListener("keydown", handleKeyDown);
  }, [toggleSidebar]);

  // The cached workspace stays hidden until the logout is confirmed.
  if (logoutError) {
    return (
      <main id="content" className="sign-in">
        <div className="sign-in-actions">
          <StatusAlert tone="critical" title="Could not confirm logout">
            Upmo could not confirm that you are logged out. Try again.
          </StatusAlert>
          <Button type="button" disabled={loggingOut} onClick={() => void logOut()}>
            Retry
          </Button>
        </div>
      </main>
    );
  }

  // The bell sits in the header, so the account stream wraps the whole frame.
  return (
    <AccountStreamProvider>
      <AppFrame
        className="shell"
        collapsed={collapsed}
        onCollapsedChange={setCollapsed}
        drawerOpened={drawerOpened}
        onDrawerOpenedChange={setDrawerOpened}
        fill={fillMain}
        mainClassName={fillMain ? "shell-main-fill" : undefined}
        header={<ShellHeader workspace={workspaceLabel} />}
        navigation={<ShellNavigation pathname={pathname} adminPaths={user.adminPaths} />}
        topBar={<ShellTopBar pathname={pathname} adminPaths={user.adminPaths} />}
        footer={<ShellFooter user={user} workspace={workspaceLabel} onLogout={() => void logOut()} />}
      >
        {denied ? (
          <StatusAlert tone="attention" className="shell-message" onDismiss={dismissDenied}>
            {redirectNotice}
          </StatusAlert>
        ) : null}
        {membersFailed ? <ReadError message="Failed to load members." onRetry={() => void members.refetch()} /> : null}
        {api.live && roles.isError ? (
          <ReadError message="Failed to load roles." onRetry={() => void roles.refetch()} />
        ) : null}
        {api.live && workspace.isError ? (
          <ReadError message="Failed to load workspace." onRetry={() => void workspace.refetch()} />
        ) : null}
        <PasskeyOffer />
        <PasswordConfirm />
        <Outlet />
      </AppFrame>
      <ActionMessages />
    </AccountStreamProvider>
  );
}
