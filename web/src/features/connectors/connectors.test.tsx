import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { BrainError, type ApiClient } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { StepUpRefused } from "../../app/passkeys";
import { AppProviders } from "../../theme";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

interface FetchCall {
  url: string;
  method: string;
  body?: string;
  headers?: Record<string, string>;
}

const NOTICE = "Not enforced yet. Agents do not use connectors yet, so these permissions are saved but not applied.";
const SUBTITLE = "GitHub, email, calendar and any MCP server. Choose what agents may do with each connector.";

// A picker tile's accessible description: its adapter label, then its description (BrandTileGrid).
function tileDescription(name: string): string {
  const ids = screen.getByRole("button", { name }).getAttribute("aria-describedby") ?? "";
  return ids
    .split(" ")
    .filter(Boolean)
    .map((id) => document.getElementById(id)?.textContent ?? "")
    .join(" ");
}

// A live brain: GET /api/session answers a signed-in person, GET
// /api/connector-grants answers an array and a PUT saves the grant. Every
// request is recorded with its headers. `probe` holds the grants answer back
// until the test lets it go. `putAnswer` replaces the PUT answer.
function stubLiveFetch(grants: unknown[] = [], probe?: Promise<void>, putAnswer?: () => Response) {
  const calls: FetchCall[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      const body = typeof init?.body === "string" ? init.body : undefined;
      const headers = init?.headers ? Object.fromEntries(new Headers(init.headers)) : undefined;
      calls.push({ url, method, body, headers });
      if (url === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "passkey", passkey_count: 1 });
      if (url === "/api/connector-grants" && method === "GET") {
        if (probe) await probe;
        return Response.json(grants);
      }
      if (url === "/api/connector-grants/github" && method === "PUT") {
        if (putAnswer) return putAnswer();
        return Response.json({ connector: "github", scope: "own", ...JSON.parse(body ?? "{}") });
      }
      return shellRead(String(input)) ?? new Response(null, { status: 404 });
    }),
  );
  return calls;
}

describe("connectors", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("renders connector page with initial cards", async () => {
    renderAt("/connectors");

    expect(await screen.findByText(SUBTITLE)).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1, name: "Connectors" })).toBeTruthy();

    expect(await screen.findByTestId("connector-card-github")).toBeTruthy();
    expect(screen.getByTestId("connector-card-slack")).toBeTruthy();
    // The stub is a demo of the finished product: no enforcement notice.
    expect(screen.queryByText(NOTICE)).toBeNull();
  });

  it("can add a new connector via multi-step wizard with connection test gate", async () => {
    renderAt("/connectors");

    expect(await screen.findByRole("heading", { level: 1, name: "Connectors" })).toBeTruthy();

    const addBtn = await screen.findByRole("link", { name: "Add connector" });
    act(() => {
      addBtn.click();
    });

    expect(await screen.findByRole("heading", { level: 1, name: "Connect a tool" })).toBeTruthy();

    // Step 1: Select Notion
    const notionBtn = screen.getByRole("button", { name: "Notion" });
    act(() => {
      notionBtn.click();
    });

    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    // Step 2: Authentication
    expect(await screen.findByText(/Notion Authentication/)).toBeTruthy();
    const tokenInput = screen.getByPlaceholderText("secret_...");
    fireEvent.change(tokenInput, { target: { value: "secret_notion_key_1234" } });

    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    // Step 3: Permissions
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    const onlyTheseRadio = screen.getByRole("radio", { name: /Only these specific resources/ });
    act(() => {
      onlyTheseRadio.click();
    });

    // Enter resource identifier
    const resourceInput = await screen.findByLabelText(/Resource IDs/);
    fireEvent.change(resourceInput, { target: { value: "workspace/engineering" } });

    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    // Step 4: Validation & Connect
    expect(await screen.findByText("Review Permissions")).toBeTruthy();
    const connectBtn = screen.getByRole("button", { name: "Connect tool" });
    expect(connectBtn.getAttribute("disabled")).not.toBeNull();

    // Run connection test
    act(() => {
      screen.getByRole("button", { name: "Test connection" }).click();
    });

    expect(await screen.findByText("Connection verified")).toBeTruthy();
    expect(connectBtn.getAttribute("disabled")).toBeNull();

    // Submit
    act(() => {
      connectBtn.click();
    });

    await waitFor(() => {
      expect(screen.getByRole("heading", { level: 1, name: "Connectors" })).toBeTruthy();
      expect(screen.getByTestId("connector-card-notion")).toBeTruthy();
      expect(screen.getByText("workspace/engineering")).toBeTruthy();
    });
  });

  it("can edit connector permissions via multi-step wizard", async () => {
    renderAt("/connectors");

    const githubCard = await screen.findByTestId("connector-card-github");
    const editBtn = within(githubCard).getByRole("button", { name: "Edit permissions" });
    act(() => {
      editBtn.click();
    });

    expect(await screen.findByRole("heading", { level: 1, name: "Edit GitHub permissions" })).toBeTruthy();
    expect(screen.getByText("Permissions & Scope")).toBeTruthy();

    // Change policy to "Allow"
    const allowRadio = screen.getByRole("radio", { name: "Allow" });
    act(() => {
      allowRadio.click();
    });

    // Advance to Validation
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    // Run test and save
    act(() => {
      screen.getByRole("button", { name: "Test connection" }).click();
    });

    expect(await screen.findByText("Connection verified")).toBeTruthy();

    act(() => {
      screen.getByRole("button", { name: "Save permissions" }).click();
    });

    await waitFor(() => {
      expect(screen.getByRole("heading", { level: 1, name: "Connectors" })).toBeTruthy();
      expect(within(screen.getByTestId("connector-card-github")).getByText("Allow")).toBeTruthy();
    });
  });

  it("can disconnect a connector", async () => {
    renderAt("/connectors");

    const slackCard = await screen.findByTestId("connector-card-slack");
    act(() => {
      within(slackCard).getByRole("button", { name: "Disconnect" }).click();
    });

    const confirm = await screen.findByRole("dialog");
    expect(
      within(confirm).getByText("This deletes your saved permissions for Slack. Agents cannot use Slack without them."),
    ).toBeTruthy();

    act(() => {
      within(confirm).getByRole("button", { name: "Disconnect connector" }).click();
    });

    await waitFor(() => {
      expect(screen.queryByTestId("connector-card-slack")).toBeNull();
    });
  });

  it("keeps the first step locked and starts at Permissions in edit mode", async () => {
    renderAt("/connectors");

    const githubCard = await screen.findByTestId("connector-card-github");
    act(() => {
      within(githubCard).getByRole("button", { name: "Edit permissions" }).click();
    });

    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    expect(screen.queryByText("Select Tool")).toBeNull();

    const toolStep = screen.getByRole("button", { name: /Tool/ });
    expect(toolStep.getAttribute("aria-disabled")).toBe("true");
    act(() => {
      toolStep.click();
    });
    expect(screen.getByText("Permissions & Scope")).toBeTruthy();
    expect(screen.queryByText("Select Tool")).toBeNull();

    // Authentication stays reachable by going back.
    act(() => {
      screen.getByRole("button", { name: "Back" }).click();
    });
    expect(await screen.findByText(/GitHub Authentication/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Back" })).toBeNull();
  });

  it("keeps Connect disabled until the connection test succeeds", async () => {
    renderAt("/connectors/new");

    expect(await screen.findByRole("heading", { level: 1, name: "Connect a tool" })).toBeTruthy();
    // The stub keeps its four steps and its own copy.
    for (const label of ["Tool", "Authentication", "Permissions", "Validation"]) {
      expect(screen.getByText(label, { exact: true })).toBeTruthy();
    }
    expect(screen.getByText(/Authenticate, define boundaries, and verify the connection\./)).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Notion" }).click();
    });
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText(/Notion Authentication/)).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    expect(
      screen.getByText("Agents can read and interact with all items accessible to this token."),
    ).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    expect(await screen.findByText("Ready to test")).toBeTruthy();
    expect(screen.queryByText(NOTICE)).toBeNull();
    expect(screen.getByRole("button", { name: "Connect tool" }).getAttribute("disabled")).not.toBeNull();
    expect(screen.getByText("You must run a passing connection test before connecting this tool.")).toBeTruthy();

    act(() => {
      screen.getByRole("button", { name: "Test connection" }).click();
    });
    expect(await screen.findByText("Connection verified")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Connect tool" }).getAttribute("disabled")).toBeNull();

    // Changing the permissions invalidates the passing test.
    act(() => {
      screen.getByRole("button", { name: "Back" }).click();
    });
    act(() => {
      screen.getByRole("radio", { name: "Block" }).click();
    });
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Ready to test")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Connect tool" }).getAttribute("disabled")).not.toBeNull();
  });

  it("shows the error and keeps Connect disabled when the connection test fails", async () => {
    // The stub (no brain) is the only place a connection test runs. GitHub is
    // already added in the stub, so the test picks Notion.
    renderAt("/connectors/new");

    expect(await screen.findByRole("heading", { level: 1, name: "Connect a tool" })).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Notion" }).click();
    });
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText(/Notion Authentication/)).toBeTruthy();
    fireEvent.change(screen.getByPlaceholderText("secret_..."), { target: { value: "invalid-token" } });
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    act(() => {
      screen.getByRole("button", { name: "Test connection" }).click();
    });

    expect(await screen.findByText("Connection failed")).toBeTruthy();
    expect(screen.getByText("Authentication failed: Invalid credentials or token.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Connect tool" }).getAttribute("disabled")).not.toBeNull();
  });

  it("UPM-103 shows the current read, change and delete rule for each connector", async () => {
    renderAt("/connectors");

    const github = await screen.findByRole("group", { name: "GitHub rules" });
    expect(within(github).getByText("Read: Allow")).toBeTruthy();
    expect(within(github).getByText("Change: Ask first")).toBeTruthy();
    expect(within(github).getByText("Delete: Ask first")).toBeTruthy();

    // Slack has no stored rule, so change follows its grant, which allows changes.
    const slack = await screen.findByRole("group", { name: "Slack rules" });
    expect(within(slack).getByText("Read: Allow")).toBeTruthy();
    expect(within(slack).getByText("Change: Allow")).toBeTruthy();
    expect(within(slack).getByText("Delete: Ask first")).toBeTruthy();
  });

  it("UPM-103 lets a person change the read and change rule and saves them", async () => {
    const client = createStubApi();
    renderAt("/connectors", client);

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });
    const save = within(dialog).getByRole("button", { name: "Save rules" });
    expect(save.getAttribute("disabled")).not.toBeNull();

    const read = within(dialog).getByRole("radiogroup", { name: "Read rule" });
    const change = within(dialog).getByRole("radiogroup", { name: "Change rule" });
    expect((within(read).getByRole("radio", { name: "Allow" }) as HTMLInputElement).checked).toBe(true);
    expect((within(change).getByRole("radio", { name: "Ask first" }) as HTMLInputElement).checked).toBe(true);

    act(() => {
      within(read).getByRole("radio", { name: "Block" }).click();
    });
    act(() => {
      within(change).getByRole("radio", { name: "Allow" }).click();
    });
    expect(save.getAttribute("disabled")).toBeNull();

    act(() => {
      save.click();
    });

    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "GitHub rules" })).toBeNull();
    });
    const group = await screen.findByRole("group", { name: "GitHub rules" });
    await waitFor(() => {
      expect(within(group).getByText("Read: Block")).toBeTruthy();
    });
    expect(within(group).getByText("Change: Allow")).toBeTruthy();
    expect(within(group).getByText("Delete: Ask first")).toBeTruthy();

    // The stub kept the rule, and delete still asks.
    expect(await client.connectors.rules.get("github")).toEqual({
      read: "block",
      change: "allow",
      delete: "ask",
    });

    // Opening the editor again starts from what was saved.
    act(() => {
      screen.getByRole("button", { name: "Edit rules for GitHub" }).click();
    });
    const again = await screen.findByRole("dialog", { name: "GitHub rules" });
    expect(
      (within(within(again).getByRole("radiogroup", { name: "Read rule" })).getByRole("radio", { name: "Block" }) as HTMLInputElement)
        .checked,
    ).toBe(true);
  });

  it("UPM-103 shows delete as fixed at ask and offers no control for it", async () => {
    renderAt("/connectors");

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });

    expect(within(dialog).getAllByRole("radiogroup")).toHaveLength(2);
    expect(within(dialog).queryByRole("radiogroup", { name: /delete/i })).toBeNull();
    expect(within(dialog).getByText("Delete")).toBeTruthy();
    expect(within(dialog).getByText("Deleting always asks first. This rule is fixed and cannot be changed.")).toBeTruthy();
  });

  it("UPM-103 leaves the saved rules alone when the editor is canceled", async () => {
    const client = createStubApi();
    renderAt("/connectors", client);

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });
    act(() => {
      within(within(dialog).getByRole("radiogroup", { name: "Read rule" })).getByRole("radio", { name: "Block" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Cancel" }).click();
    });

    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "GitHub rules" })).toBeNull();
    });
    expect(within(screen.getByRole("group", { name: "GitHub rules" })).getByText("Read: Allow")).toBeTruthy();
    expect((await client.connectors.rules.get("github")).read).toBe("allow");
  });

  it.each([
    [403, "forbidden", "You are not allowed to change these rules. Nothing was saved."],
    [500, "server", "Rules could not be saved. Nothing changed. Try again."],
  ])("UPM-103 explains a failed save (%i) and keeps the person signed in", async (status, code, message) => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      connectors: {
        ...stub.connectors,
        rules: {
          get: stub.connectors.rules.get,
          async put() {
            throw new BrainError(status, code);
          },
        },
      },
    };
    const history = renderAt("/connectors", client);

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });
    act(() => {
      within(within(dialog).getByRole("radiogroup", { name: "Change rule" })).getByRole("radio", { name: "Block" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Save rules" }).click();
    });

    const alert = await within(dialog).findByRole("alert");
    expect(alert.textContent).toContain(message);
    // The dialog stays open with the choice kept, and nothing was signed out.
    expect(
      (within(within(dialog).getByRole("radiogroup", { name: "Change rule" })).getByRole("radio", { name: "Block" }) as HTMLInputElement)
        .checked,
    ).toBe(true);
    expect(history.location.pathname).toBe("/connectors");
    expect(screen.queryByLabelText("Email")).toBeNull();
    expect(screen.getByRole("button", { name: /^User account:/ })).toBeTruthy();
    expect(within(screen.getByRole("group", { name: "GitHub rules" })).getByText("Change: Ask first")).toBeTruthy();
  });

  // Saves the GitHub rules with a put that throws failure; returns the history.
  async function failSave(failure: Error) {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      connectors: {
        ...stub.connectors,
        rules: {
          get: stub.connectors.rules.get,
          async put() {
            throw failure;
          },
        },
      },
    };
    const history = renderAt("/connectors?tab=rules", client);
    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });
    act(() => {
      within(within(dialog).getByRole("radiogroup", { name: "Change rule" })).getByRole("radio", { name: "Block" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Save rules" }).click();
    });
    return { history, dialog };
  }

  it("UPM-535 a save that answers 401 unauthorized goes to /login and remembers the page", async () => {
    sessionStorage.clear();
    const { history } = await failSave(new BrainError(401, "unauthorized"));
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(history.location.pathname).toBe("/login");
    expect(sessionStorage.getItem("upmo.return")).toBe("/connectors?tab=rules");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
  });

  it("UPM-535 a refused passkey step-up keeps the person on the page", async () => {
    sessionStorage.clear();
    const { history, dialog } = await failSave(new StepUpRefused());
    expect((await within(dialog).findByRole("alert")).textContent).toContain(
      "That passkey was not accepted. Use a passkey saved for this account.",
    );
    expect(history.location.pathname).toBe("/connectors");
    expect(screen.queryByLabelText("Email")).toBeNull();
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
  });

  it("UPM-103 shows no rules, and no edit button, when the rules cannot be read", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      connectors: {
        ...stub.connectors,
        rules: {
          async get() {
            throw new BrainError(404, "not_found");
          },
          put: stub.connectors.rules.put,
        },
      },
    };
    renderAt("/connectors", client);

    await waitFor(() => {
      expect(screen.getAllByText("Rules are not available.")).toHaveLength(3);
    });
    expect(screen.queryByRole("group", { name: "GitHub rules" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Edit rules for GitHub" })).toBeNull();
    expect(screen.queryByText(/Read: /)).toBeNull();
  });

  it("UPM-103 keeps stub rules per connector, fixes delete at ask and refuses an unknown policy", async () => {
    const api = createStubApi();

    expect(await api.connectors.rules.get("github")).toEqual({ read: "allow", change: "ask", delete: "ask" });
    expect(await api.connectors.rules.get("slack")).toEqual({ read: "allow", change: "allow", delete: "ask" });

    const saved = await api.connectors.rules.put("slack", { read: "ask", change: "block" });
    expect(saved).toEqual({ read: "ask", change: "block", delete: "ask" });
    expect(await api.connectors.rules.get("slack")).toEqual(saved);
    expect((await api.connectors.rules.get("github")).read).toBe("allow");

    // A delete sent anyway is ignored.
    const sneaky = { read: "allow", change: "allow", delete: "allow" } as unknown as Parameters<
      typeof api.connectors.rules.put
    >[1];
    expect((await api.connectors.rules.put("slack", sneaky)).delete).toBe("ask");

    await expect(
      api.connectors.rules.put("slack", { read: "maybe", change: "allow" } as never),
    ).rejects.toThrow("Choose allow, ask or block.");
    expect((await api.connectors.rules.get("slack")).read).toBe("allow");

    await expect(api.connectors.rules.get("Not A Slug")).rejects.toMatchObject({ status: 400 });

    // Disconnecting a connector drops its rules: there is nothing to read, and
    // nothing to write, until it is connected again.
    await api.connectors.remove("slack");
    await expect(api.connectors.rules.get("slack")).rejects.toMatchObject({ status: 404 });
    await expect(api.connectors.rules.put("slack", { read: "allow", change: "allow" })).rejects.toMatchObject({
      status: 404,
    });
    await api.connectors.put({
      connector: "slack",
      scope: "own",
      resource_scope: "all",
      resource_ids: [],
      changes: "ask",
    });
    expect(await api.connectors.rules.get("slack")).toEqual({ read: "allow", change: "ask", delete: "ask" });
  });

  it("UPM-103 returns not found, not default rules, for a connector that is not connected", async () => {
    const api = createStubApi();

    await expect(api.connectors.rules.get("notion")).rejects.toMatchObject({ status: 404 });
    await expect(api.connectors.rules.put("notion", { read: "block", change: "block" })).rejects.toMatchObject({
      status: 404,
    });
    // The refused write left nothing behind.
    await expect(api.connectors.rules.get("notion")).rejects.toMatchObject({ status: 404 });
    expect((await api.connectors.list()).some((grant) => grant.connector === "notion")).toBe(false);
  });

  it("UPM-103 keeps one change rule: saving rules moves the card, and editing permissions moves the rules", async () => {
    const client = createStubApi();
    renderAt("/connectors", client);

    const card = await screen.findByTestId("connector-card-github");
    expect(within(card).getByText("Ask first")).toBeTruthy();

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });
    act(() => {
      within(within(dialog).getByRole("radiogroup", { name: "Change rule" })).getByRole("radio", { name: "Allow" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Save rules" }).click();
    });

    await waitFor(() => {
      expect(within(screen.getByTestId("connector-card-github")).getByText("Allow")).toBeTruthy();
    });
    expect(within(screen.getByTestId("connector-card-github")).queryByText("Ask first")).toBeNull();
    expect(within(screen.getByRole("group", { name: "GitHub rules" })).getByText("Change: Allow")).toBeTruthy();
    expect((await client.connectors.list()).find((grant) => grant.connector === "github")?.changes).toBe("allow");

    // The other way round: the permissions wizard is the same rule.
    const grant = (await client.connectors.list()).find((item) => item.connector === "github");
    await client.connectors.put({ ...grant!, changes: "block" });
    expect((await client.connectors.rules.get("github")).change).toBe("block");
  });

  it("UPM-103 shows a global connector's rules read only with a Global marker", async () => {
    const client = createStubApi();
    renderAt("/connectors", client);

    const rules = await screen.findByRole("group", { name: "Google Drive rules" });
    expect(within(rules).getByText("Global")).toBeTruthy();
    expect(within(rules).getByText("Read: Allow")).toBeTruthy();
    expect(within(rules).getByText("Change: Ask first")).toBeTruthy();
    expect(within(rules).getByText("Delete: Ask first")).toBeTruthy();

    // No editor, no permissions wizard and no disconnect for a connector the person does not own.
    expect(screen.queryByRole("button", { name: "Edit rules for Google Drive" })).toBeNull();
    const card = screen.getByTestId("connector-card-google-drive");
    expect(within(card).queryByRole("button", { name: "Edit permissions" })).toBeNull();
    expect(within(card).queryByRole("button", { name: "Disconnect" })).toBeNull();

    // Their own connectors stay editable and carry no marker.
    expect(within(screen.getByRole("group", { name: "GitHub rules" })).queryByText("Global")).toBeNull();
    expect(screen.getByRole("button", { name: "Edit rules for GitHub" })).toBeTruthy();
    expect(within(screen.getByTestId("connector-card-github")).getByRole("button", { name: "Disconnect" })).toBeTruthy();
  });

  it("UPM-103 refuses to change, edit or remove a global connector", async () => {
    const api = createStubApi();
    const before = await api.connectors.rules.get("google-drive");

    await expect(api.connectors.rules.put("google-drive", { read: "block", change: "block" })).rejects.toMatchObject({
      status: 403,
    });
    const grant = (await api.connectors.list()).find((item) => item.connector === "google-drive")!;
    expect(grant.scope).toBe("global");
    await expect(api.connectors.put({ ...grant, changes: "allow" })).rejects.toMatchObject({ status: 403 });
    await expect(api.connectors.remove("google-drive")).rejects.toMatchObject({ status: 403 });

    expect(await api.connectors.rules.get("google-drive")).toEqual(before);
    expect((await api.connectors.list()).filter((item) => item.scope === "own").length).toBeGreaterThan(0);
  });

  it("UPM-103 opens no permissions wizard for a global connector", async () => {
    renderAt("/connectors/google-drive/edit");

    expect(await screen.findByRole("heading", { level: 1, name: "Global connector" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Save permissions" })).toBeNull();
    expect(screen.getByRole("link", { name: "Back to Connectors" })).toBeTruthy();
  });

  it("UPM-103 reads rules from the API and not from fixtures when the live backend serves the grants", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/session") return Response.json({ user_id: "ada" });
        if (String(input) === "/api/connector-grants" && !init?.method) {
          return Response.json([{ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" }]);
        }
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    const brain = createBrainApi();
    const get = vi.fn<ApiClient["connectors"]["rules"]["get"]>(brain.connectors.rules.get);
    const client: ApiClient = { ...brain, connectors: { ...brain.connectors, rules: { get, put: brain.connectors.rules.put } } };
    renderAt("/connectors", client);

    expect(await screen.findByTestId("connector-card-github")).toBeTruthy();
    expect(screen.getByText("Rules are not available.")).toBeTruthy();
    expect(screen.queryByRole("group", { name: "GitHub rules" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Edit rules for GitHub" })).toBeNull();
    expect(get).not.toHaveBeenCalled();
  });

  it("UPM-498 reads the grant list once on mount, with no probe first", async () => {
    let calls = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/api/session") return Response.json({ user_id: "ada" });
        if (String(input) === "/api/connector-grants" && !init?.method) {
          calls += 1;
          return Response.json([{ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" }]);
        }
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    renderAt("/connectors", createBrainApi());

    expect(await screen.findByTestId("connector-card-github")).toBeTruthy();
    expect(calls).toBe(1);
  });

  it("UPM-207 opens the editor for a connector that was connected in the same session", async () => {
    const grants: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/api/session") return Response.json({ user_id: "ada" });
        if (url === "/api/connector-grants" && !init?.method) {
          return Response.json(grants);
        }
        if (url === "/api/connector-grants/github" && init?.method === "PUT") {
          grants.push({ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" });
          return new Response(null, { status: 204 });
        }
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    const history = renderAt("/connectors/new", createBrainApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Connect a tool" })).toBeTruthy();
    expect(await screen.findByText("Review", { exact: true })).toBeTruthy();
    for (let step = 0; step < 2; step += 1) {
      act(() => {
        screen.getByRole("button", { name: "Continue" }).click();
      });
    }
    act(() => {
      screen.getByRole("button", { name: "Connect tool" }).click();
    });
    expect(await screen.findByTestId("connector-card-github")).toBeTruthy();

    // The editor reads the same grants. A probe cached before the connect
    // would still say "no grants" and show "Connector not found".
    act(() => {
      history.push("/connectors/github/edit");
    });
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    expect(screen.queryByText("Connector not found")).toBeNull();

    // The picker reads the same refreshed grants and marks GitHub as added.
    act(() => {
      history.push("/connectors/new");
    });
    expect(await screen.findByText("Select Tool")).toBeTruthy();
    expect(tileDescription("GitHub")).toBe("Added Repositories, issues and pull requests");
  });

  it("UPM-497 connects a tool on a live brain with no credentials and no connection test", async () => {
    const calls = stubLiveFetch();
    const history = renderAt("/connectors/new", createBrainApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Connect a tool" })).toBeTruthy();
    expect(await screen.findByText("Review", { exact: true })).toBeTruthy();
    expect(
      screen.getByText("Link tools, APIs, and MCP servers, and choose what agents may do with them."),
    ).toBeTruthy();
    expect(screen.queryByText(/Authenticate, define boundaries, and verify the connection\./)).toBeNull();
    for (const label of ["Tool", "Permissions", "Review"]) {
      expect(screen.getByText(label, { exact: true })).toBeTruthy();
    }
    expect(screen.getByText("Check and save", { exact: true })).toBeTruthy();
    expect(screen.queryByText("Authentication")).toBeNull();
    expect(screen.queryByText("Validation")).toBeNull();
    // Nothing is added yet, so GitHub is not marked and stays the default pick.
    expect(tileDescription("GitHub")).toBe("Repositories, issues and pull requests");
    expect(screen.getByRole("button", { name: "GitHub" }).getAttribute("aria-pressed")).toBe("true");

    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    expect(screen.getByText("Agents can read and interact with all items in this tool.")).toBeTruthy();
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(screen.queryByLabelText(/Token|API Key|Endpoint/i)).toBeNull();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    expect(await screen.findByText("Review Permissions")).toBeTruthy();
    expect(screen.getAllByText(NOTICE)).toHaveLength(1);
    expect(screen.getByText("Upmo does not test the connection.")).toBeTruthy();
    expect(document.body.textContent).not.toContain("Agents get these permissions when you save.");
    expect(document.body.textContent).not.toContain("Test connection");
    expect(document.body.textContent).not.toContain("Connection verified");
    expect(document.body.textContent).not.toContain("Connection Verification");
    expect(document.body.textContent).not.toContain("passing connection test");
    const connect = screen.getByRole("button", { name: "Connect tool" });
    expect(connect.getAttribute("disabled")).toBeNull();

    act(() => {
      connect.click();
    });
    await waitFor(() => {
      expect(history.location.pathname).toBe("/connectors");
    });
    const puts = calls.filter((call) => call.method === "PUT");
    // A create sends no If-Match, so the brain refuses it over a saved grant.
    expect(puts).toEqual([
      {
        url: "/api/connector-grants/github",
        method: "PUT",
        body: JSON.stringify({ resource_scope: "all", resource_ids: [], changes: "ask" }),
        headers: { "content-type": "application/json" },
      },
    ]);
    expect(calls.some((call) => call.url.includes("/api/connectors/test"))).toBe(false);
  });

  it("UPM-497 never calls the stub connection test on a live brain", async () => {
    stubLiveFetch();
    const brain = createBrainApi();
    const test = vi.fn<ApiClient["connectors"]["test"]>(brain.connectors.test);
    const client: ApiClient = { ...brain, connectors: { ...brain.connectors, test } };
    const history = renderAt("/connectors/new", client);

    expect(await screen.findByText("Review", { exact: true })).toBeTruthy();
    for (let step = 0; step < 2; step += 1) {
      act(() => {
        screen.getByRole("button", { name: "Continue" }).click();
      });
    }
    act(() => {
      screen.getByRole("button", { name: "Connect tool" }).click();
    });
    await waitFor(() => {
      expect(history.location.pathname).toBe("/connectors");
    });
    expect(test).toHaveBeenCalledTimes(0);
  });

  it("UPM-497 edits a live grant from Permissions with Cancel, no Back and no token field", async () => {
    const calls = stubLiveFetch([
      { connector: "github", resource_scope: "these", resource_ids: ["o/r"], changes: "allow" },
    ]);
    const history = renderAt("/connectors/github/edit", createBrainApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Edit GitHub permissions" })).toBeTruthy();
    expect(screen.getByText("Permissions & Scope")).toBeTruthy();
    expect(screen.getByText("Review", { exact: true })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Cancel" }).getAttribute("href")).toBe("/connectors");
    expect(screen.queryByRole("button", { name: "Back" })).toBeNull();
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(screen.queryByLabelText(/Token|API Key|Endpoint/i)).toBeNull();

    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Review Permissions")).toBeTruthy();
    expect(screen.getAllByText(NOTICE)).toHaveLength(1);
    const save = screen.getByRole("button", { name: "Save permissions" });
    expect(save.getAttribute("disabled")).toBeNull();
    expect(document.body.textContent).not.toContain("Test connection");

    // Back on Review goes to Permissions.
    act(() => {
      screen.getByRole("button", { name: "Back" }).click();
    });
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });

    act(() => {
      screen.getByRole("button", { name: "Save permissions" }).click();
    });
    await waitFor(() => {
      expect(history.location.pathname).toBe("/connectors");
    });
    // An edit sends If-Match: *, so the brain refuses it once the grant is gone.
    expect(calls.filter((call) => call.method === "PUT")).toEqual([
      {
        url: "/api/connector-grants/github",
        method: "PUT",
        body: JSON.stringify({ resource_scope: "these", resource_ids: ["o/r"], changes: "allow" }),
        headers: { "content-type": "application/json", "if-match": "*" },
      },
    ]);
    expect(calls.some((call) => call.url.includes("/api/connectors/test"))).toBe(false);
  });

  it("UPM-497 goes back from live Permissions to Tool in create mode", async () => {
    stubLiveFetch();
    renderAt("/connectors/new", createBrainApi());

    expect(await screen.findByText("Review", { exact: true })).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Permissions & Scope")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Back" }).click();
    });
    expect(await screen.findByText("Select Tool")).toBeTruthy();
  });

  it("UPM-497 shows the loading shell, not the stub wizard, while the live grants read is pending", async () => {
    let release = () => {};
    const probe = new Promise<void>((resolve) => {
      release = resolve;
    });
    stubLiveFetch([], probe);
    renderAt("/connectors/new", createBrainApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Loading connector..." })).toBeTruthy();
    expect(screen.queryByText("Authentication")).toBeNull();
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(screen.queryByRole("button", { name: "Continue" })).toBeNull();

    await act(async () => {
      release();
    });
    expect(await screen.findByText("Review", { exact: true })).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1, name: "Connect a tool" })).toBeTruthy();
    expect(screen.queryByText("Authentication")).toBeNull();
  });

  it("UPM-530 shows the enforcement notice on the live list", async () => {
    stubLiveFetch([{ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" }]);
    renderAt("/connectors", createBrainApi());

    expect(await screen.findByTestId("connector-card-github")).toBeTruthy();
    expect(screen.getAllByText(NOTICE)).toHaveLength(1);
  });

  it("UPM-530 opens an added connector from the picker in edit mode with its saved permissions", async () => {
    const calls = stubLiveFetch([
      { connector: "github", resource_scope: "these", resource_ids: ["o/r"], changes: "allow" },
    ]);
    const history = renderAt("/connectors/new", createBrainApi());

    expect(await screen.findByText("Select Tool")).toBeTruthy();
    expect(tileDescription("GitHub")).toBe("Added Repositories, issues and pull requests");
    expect(tileDescription("Notion")).toBe("Pages, databases and workspaces");
    // The first pick is never an added tool, so nothing is selected and Continue waits.
    expect(document.querySelectorAll('.upmo-brandtile[aria-pressed="true"]')).toHaveLength(0);
    expect(screen.getByRole("button", { name: "Continue" }).getAttribute("disabled")).not.toBeNull();

    act(() => {
      screen.getByRole("button", { name: "GitHub" }).click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Edit GitHub permissions" })).toBeTruthy();
    expect(history.location.pathname).toBe("/connectors/github/edit");
    expect((screen.getByRole("radio", { name: "Allow" }) as HTMLInputElement).checked).toBe(true);
    expect((screen.getByLabelText(/Resource IDs/) as HTMLInputElement).value).toBe("o/r");
    expect(calls.filter((call) => call.method === "PUT")).toEqual([]);

    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    expect(await screen.findByText("Review Permissions")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Save permissions" }).click();
    });
    await waitFor(() => {
      expect(history.location.pathname).toBe("/connectors");
    });
    expect(calls.filter((call) => call.method === "PUT")).toEqual([
      {
        url: "/api/connector-grants/github",
        method: "PUT",
        body: JSON.stringify({ resource_scope: "these", resource_ids: ["o/r"], changes: "allow" }),
        headers: { "content-type": "application/json", "if-match": "*" },
      },
    ]);
  });

  it("UPM-530 explains a create refused because the connector is already added", async () => {
    // A stale picker: the list said nothing was added, but the brain has a GitHub grant.
    stubLiveFetch([], undefined, () => Response.json({ error: "connector already added" }, { status: 409 }));
    const history = renderAt("/connectors/new", createBrainApi());

    expect(await screen.findByText("Review", { exact: true })).toBeTruthy();
    for (let step = 0; step < 2; step += 1) {
      act(() => {
        screen.getByRole("button", { name: "Continue" }).click();
      });
    }
    act(() => {
      screen.getByRole("button", { name: "Connect tool" }).click();
    });

    // The wizard's own Error alert; the shell repeats the message in its own alert.
    expect((await screen.findByRole("alert", { name: "Error" })).textContent).toContain(
      "This connector is already added. Open it from Connectors to change its permissions.",
    );
    expect(history.location.pathname).toBe("/connectors/new");
  });

  it("UPM-530 explains an edit refused because the connector was disconnected", async () => {
    // A stale edit: the grant was disconnected in another tab.
    stubLiveFetch(
      [{ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" }],
      undefined,
      () => Response.json({ error: "connector not added" }, { status: 412 }),
    );
    const history = renderAt("/connectors/github/edit", createBrainApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Edit GitHub permissions" })).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Continue" }).click();
    });
    act(() => {
      screen.getByRole("button", { name: "Save permissions" }).click();
    });

    // The wizard's own Error alert; the shell repeats the message in its own alert.
    expect((await screen.findByRole("alert", { name: "Error" })).textContent).toContain(
      "This connector is no longer added. Add it again from Connectors.",
    );
    expect(history.location.pathname).toBe("/connectors/github/edit");
  });

  it("UPM-530 opens a global connector from the picker read only", async () => {
    const history = renderAt("/connectors/new");

    expect(await screen.findByText("Select Tool")).toBeTruthy();
    expect(tileDescription("Google Drive")).toBe("Added Docs, sheets, and workspace storage");
    act(() => {
      screen.getByRole("button", { name: "Google Drive" }).click();
    });

    expect(await screen.findByRole("heading", { level: 1, name: "Global connector" })).toBeTruthy();
    expect(history.location.pathname).toBe("/connectors/google-drive/edit");
    expect(screen.queryByRole("button", { name: "Save permissions" })).toBeNull();
  });

  it("UPM-103 links each rule control to its description", async () => {
    renderAt("/connectors");

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });

    for (const [name, hint] of [
      ["Read rule", /Looking things up/],
      ["Change rule", /Creating or editing/],
    ] as const) {
      const control = within(dialog).getByRole("radiogroup", { name });
      const id = control.getAttribute("aria-describedby");
      expect(id).toBeTruthy();
      expect(document.getElementById(id ?? "")?.textContent).toMatch(hint);
    }
  });

  it("UPM-103 shows the reason when a rule is rejected as invalid", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      connectors: {
        ...stub.connectors,
        rules: {
          get: stub.connectors.rules.get,
          async put() {
            throw new BrainError(400, "bad_request", "Change cannot be blocked while a task is running.");
          },
        },
      },
    };
    renderAt("/connectors", client);

    fireEvent.click(await screen.findByRole("button", { name: "Edit rules for GitHub" }));
    const dialog = await screen.findByRole("dialog", { name: "GitHub rules" });
    act(() => {
      within(within(dialog).getByRole("radiogroup", { name: "Change rule" })).getByRole("radio", { name: "Block" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Save rules" }).click();
    });

    const alert = await within(dialog).findByRole("alert");
    expect(alert.textContent).toContain("Change cannot be blocked while a task is running.");
    expect(alert.textContent).not.toContain("Try again");
  });

  it("filters the tool tiles and shows the empty state", async () => {
    renderAt("/connectors/new");

    const filter = await screen.findByPlaceholderText("Filter tools...");
    fireEvent.change(filter, { target: { value: "zzz" } });
    expect(await screen.findByText(/No connectors found matching/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "GitHub" })).toBeNull();

    fireEvent.change(filter, { target: { value: "notion" } });
    expect(await screen.findByRole("button", { name: "Notion" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Slack" })).toBeNull();
  });

  it("UPM-498 shows the error and Retry when the brain cannot list grants, never the sample connectors", async () => {
    let reads = 0;
    let failing = true;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/api/session") return Response.json({ user_id: "ada" });
        if (url === "/api/connector-grants" && !init?.method) {
          reads += 1;
          if (failing) return Response.json({ error: "internal" }, { status: 500 });
          return Response.json([{ connector: "notion", resource_scope: "all", resource_ids: [], changes: "ask" }]);
        }
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    renderAt("/connectors", createBrainApi());

    expect(await screen.findByText("Failed to load connectors.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(screen.queryByTestId("connector-card-github")).toBeNull();
    expect(screen.queryByTestId("connector-card-slack")).toBeNull();
    expect(screen.queryByTestId("connector-card-google-drive")).toBeNull();
    expect(screen.queryByText("Connect your tools")).toBeNull();
    // The first read and two retries on a 500.
    expect(reads).toBe(3);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByTestId("connector-card-notion")).toBeTruthy();
    expect(screen.queryByText("Failed to load connectors.")).toBeNull();
    expect(reads).toBe(4);
  });

  it("UPM-498 shows the error and Retry when the connector form cannot read grants, never the stub wizard", async () => {
    let reads = 0;
    let failing = true;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/api/session") return Response.json({ user_id: "ada" });
        if (url === "/api/connector-grants" && !init?.method) {
          reads += 1;
          if (failing) return Response.json({ error: "internal" }, { status: 500 });
          return Response.json([{ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" }]);
        }
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    renderAt("/connectors/github/edit", createBrainApi());

    expect(await screen.findByText("Failed to load connectors.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(screen.queryByText("Permissions & Scope")).toBeNull();
    expect(screen.queryByText("Authentication")).toBeNull();
    expect(screen.queryByText("Connector not found")).toBeNull();
    // The first read and two retries on a 500.
    expect(reads).toBe(3);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { level: 1, name: "Edit GitHub permissions" })).toBeTruthy();
    expect(screen.queryByText("Failed to load connectors.")).toBeNull();
    expect(reads).toBe(4);
  });
});

/** The reads every live shell makes: ada as Owner, the roles, and the workspace name. */
function shellRead(path: string): Response | undefined {
  if (path.endsWith("/api/members")) {
    return Response.json([
      {
        id: "ada",
        name: "Ada Lovelace",
        email: "ada@example.com",
        invited: false,
        teams: [],
        role: { id: "role-owner", name: "Owner", system: "owner" },
      },
    ]);
  }
  if (path.endsWith("/api/roles")) {
    return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage", "teams:manage", "roles:manage"] }]);
  }
  if (path.endsWith("/api/workspace")) return Response.json({ name: "Northwind" });
  return undefined;
}

describe("UPM-540 empty connectors", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("offers one Add connector and does not repeat the subtitle in the empty card", async () => {
    stubLiveFetch([]);
    renderAt("/connectors", createBrainApi());
    expect(await screen.findByRole("heading", { level: 3, name: "Connect your tools" })).toBeTruthy();
    expect(screen.getAllByRole("link", { name: "Add connector" })).toHaveLength(1);
    expect(screen.getAllByText(SUBTITLE)).toHaveLength(1);
    expect(screen.getAllByText(NOTICE)).toHaveLength(1);
    expect(
      screen.getAllByText("Nothing is connected yet. Add your first connector to choose what agents may do with it."),
    ).toHaveLength(1);
  });
});

const memberConnectorsOff = "Your workspace has turned off member connectors.";

// A live brain whose workspace has the member connectors switch as given and
// whose sharing answer says whether the person manages settings.
function stubSwitchFetch(memberConnectors: boolean, canShare: boolean, grants: unknown[]) {
  const calls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      calls.push(url);
      if (url === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "passkey", passkey_count: 1 });
      if (url === "/api/connector-grants") return Response.json(grants);
      if (url === "/api/providers/sharing") return Response.json({ can_share: canShare });
      if (url === "/api/workspace") {
        return Response.json({
          name: "Northwind",
          logo_url: "",
          time_zone: "UTC",
          locale: "en-US",
          default_route: "",
          default_agent_id: null,
          allow_member_providers: true,
          allow_member_routes: true,
          allow_member_connectors: memberConnectors,
          allow_member_agents: true,
          audit_client_details: true,
          sso_required: false,
          updated_at: "2026-12-01T00:00:00Z",
        });
      }
      return shellRead(url) ?? new Response(null, { status: 404 });
    }),
  );
  return calls;
}

const githubGrant = { connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" };

describe("UPM-560 member connectors switch", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-560 5.a says member connectors are off and offers no add, edit or disconnect", async () => {
    stubSwitchFetch(false, false, [githubGrant]);
    renderAt("/connectors", createBrainApi());

    expect(await screen.findByText(memberConnectorsOff)).toBeTruthy();
    const card = await screen.findByTestId("connector-card-github");
    expect(screen.queryByRole("link", { name: "Add connector" })).toBeNull();
    expect(within(card).queryByRole("button", { name: "Edit permissions" })).toBeNull();
    expect(within(card).queryByRole("button", { name: "Disconnect" })).toBeNull();
  });

  it("UPM-560 5.a offers no Add connector on the empty page while off", async () => {
    stubSwitchFetch(false, false, []);
    renderAt("/connectors", createBrainApi());

    expect(await screen.findByText(memberConnectorsOff)).toBeTruthy();
    expect(await screen.findByRole("heading", { level: 3, name: "Connect your tools" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Add connector" })).toBeNull();
  });

  it.each([
    ["/connectors/new", "Connect a tool"],
    ["/connectors/github/edit", "Edit connector"],
  ])("UPM-560 5.a shows the notice and no wizard on %s while off", async (path, heading) => {
    stubSwitchFetch(false, false, [githubGrant]);
    renderAt(path, createBrainApi());

    expect(await screen.findByText(memberConnectorsOff)).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1, name: heading })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Continue" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Save permissions" })).toBeNull();
    expect(screen.queryByRole("radio", { name: /Only these specific resources/ })).toBeNull();
  });

  it.each([
    ["off and may manage settings", false, true],
    ["on and may not manage settings", true, false],
  ])("UPM-560 offers add, edit and disconnect with the switch %s", async (_, memberConnectors, canShare) => {
    const calls = stubSwitchFetch(memberConnectors, canShare, [githubGrant]);
    renderAt("/connectors", createBrainApi());

    const card = await screen.findByTestId("connector-card-github");
    await waitFor(() => {
      expect(calls).toContain("/api/providers/sharing");
      expect(calls).toContain("/api/workspace");
    });
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByRole("link", { name: "Add connector" })).toBeTruthy();
    expect(within(card).getByRole("button", { name: "Edit permissions" })).toBeTruthy();
    expect(within(card).getByRole("button", { name: "Disconnect" })).toBeTruthy();
    expect(screen.queryByText(memberConnectorsOff)).toBeNull();
  });
});
