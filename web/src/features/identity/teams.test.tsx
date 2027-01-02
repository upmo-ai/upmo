import { createMemoryHistory } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import { failThenRecover, failingRead, findLoadError, holdTryAgain, loadError } from "../../test/failing-read";
import { createStubApi } from "../../test/stub-api";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

describe("teams page", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-498 shows the error and Try again when the brain cannot list teams, never the sample teams", async () => {
    let reads = 0;
    let failing = true;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const url = String(input);
        if (url.endsWith("/api/teams")) {
          reads += 1;
          if (failing) return Response.json({ error: "internal" }, { status: 500 });
          return Response.json([{ id: "team-design", name: "Design" }]);
        }
        if (url.endsWith("/api/session")) {
          return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey" });
        }
        if (url.endsWith("/api/passkeys")) return Response.json([{ id: "passkey" }]);
        if (url.endsWith("/api/roles")) {
          return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["teams:manage"] }]);
        }
        if (url.endsWith("/api/members")) {
          return Response.json([
            {
              id: "ada",
              name: "Ada",
              email: "ada@example.com",
              invited: false,
              teams: ["Design"],
              role: { id: "role-owner", name: "Owner", system: "owner" },
            },
          ]);
        }
        return shellRead(String(input)) ?? new Response("missing", { status: 404 });
      }),
    );
    renderAt("/admin/teams", createBrainApi());

    expect(await screen.findByText("Failed to load teams.", undefined, { timeout: 3000 })).toBeTruthy();
    const table = screen.getByRole("table", { name: "Teams" });
    expect(within(table).queryByText("Finance")).toBeNull();
    expect(within(table).queryByText("Ops")).toBeNull();
    // The first read and two retries on a 500.
    expect(reads).toBe(3);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await within(table).findByText("Design")).toBeTruthy();
    expect(within(table).getByText("Ada")).toBeTruthy();
    expect(screen.queryByText("Failed to load teams.")).toBeNull();
    expect(reads).toBe(4);
  });

  it("shows the sample teams on the stub without asking the brain", async () => {
    const fetcher = vi.fn<typeof fetch>(async () => new Response("missing", { status: 404 }));
    vi.stubGlobal("fetch", fetcher);
    renderAt("/admin/teams");

    const table = await screen.findByRole("table", { name: "Teams" });
    expect(await within(table).findByText("Finance")).toBeTruthy();
    expect(within(table).getByText("Ops")).toBeTruthy();
    const asked = fetcher.mock.calls.map(([input]) => String(input));
    expect(asked.filter((url) => url !== "/api/session")).toEqual([]);
  });
});

type Answer = (init?: RequestInit) => Response | Promise<Response>;

/**
 * The Teams page on a live brain for ada, who has a password and no passkey.
 * The first new team is stale; answers can change while a test runs.
 */
function brain(overrides: { members?: Answer; teams?: Answer; postTeam?: Answer; verify?: Answer } = {}) {
  const state = { log: [] as string[], bodies: {} as Record<string, unknown[]>, ...overrides };
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (request, init) => {
      const path = String(request);
      const method = init?.method ?? "GET";
      state.log.push(`${method} ${path}`);
      if (typeof init?.body === "string") (state.bodies[`${method} ${path}`] ??= []).push(JSON.parse(init.body));
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      if (path === "/api/members") {
        if (state.members) return state.members();
        return Response.json([
          { id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } },
        ]);
      }
      if (path === "/api/roles") {
        return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["teams:manage"] }]);
      }
      if (path === "/api/teams" && method === "POST") {
        const first = state.bodies["POST /api/teams"]?.length === 1;
        return state.postTeam ? state.postTeam(init) : first ? stale() : Response.json({ id: "team-platform" });
      }
      if (path === "/api/teams") return state.teams ? state.teams() : Response.json([]);
      if (path === "/api/passkeys") return Response.json([]);
      // The server decides: with no passkey to prompt for, it names the password.
      if (path === "/api/passkeys/step-up/options") return Response.json({ error: "use password" }, { status: 409 });
      if (path === "/api/session/verify/password") return state.verify ? state.verify(init) : new Response(null, { status: 204 });
      if (path === "/api/workspace") return Response.json({ name: "Northwind" });
      if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
        return Response.json([]);
      }
      return Response.json({ error: "not found" }, { status: 404 });
    }),
  );
  return state;
}

const dialogName = { name: "Confirm your password" };

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}
const stale = (): Response => Response.json({ error: "sign in again" }, { status: 403 });

/** Submits a new team, which is stale, so the step-up opens. */
async function askForPassword() {
  await screen.findByRole("button", { name: "New team" });
  fireEvent.change(screen.getByLabelText("Team name"), { target: { value: "Platform" } });
  fireEvent.click(screen.getByRole("button", { name: "New team" }));
  return screen.findByRole("dialog", dialogName);
}

function confirm(dialog: HTMLElement) {
  fireEvent.change(within(dialog).getByLabelText("Password"), { target: { value: "correct horse" } });
  fireEvent.click(within(dialog).getByRole("button", { name: "Confirm password" }));
}

describe("teams page when a read is tried again", () => {
  const design = () => Response.json([{ id: "team-design", name: "Design" }]);
  const adaInDesign = () =>
    Response.json([
      { id: "ada", name: "Ada", email: "ada@example.com", invited: false, teams: ["Design"], role: { id: "role-owner", name: "Owner", system: "owner" } },
    ]);
  const table = () => within(screen.getByRole("table", { name: "Teams" }));

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-593 keeps the teams error while Try again reads", async () => {
    const teams = failingRead();
    const state = brain({ teams: teams.answer, members: adaInDesign });
    const memberReads = () => state.log.filter((line) => line === "GET /api/members").length;
    renderAt("/admin/teams", createBrainApi());
    await findLoadError("Failed to load teams.");
    const before = memberReads();

    await failThenRecover("Failed to load teams.", teams, design, () => {
      expect(table().queryByText("Design")).toBeNull();
      expect(memberReads()).toBe(before);
    });
    expect(table().getByText("Design")).toBeTruthy();
    expect(table().getByText("Ada")).toBeTruthy();
    expect(memberReads()).toBe(before);
  });

  it("UPM-593 keeps the teams error until both failed reads succeed", async () => {
    const teams = failingRead();
    const members = failingRead();
    let guarded = false;
    brain({
      teams: teams.answer,
      // The /admin guard's read, shared with the shell, comes first and succeeds.
      members: () => {
        if (guarded) return members.answer();
        guarded = true;
        return adaInDesign();
      },
    });
    renderAt("/admin/teams", createBrainApi());
    await waitFor(() => expect([teams.count, members.count]).toEqual([3, 3]), { timeout: 3000 });
    await findLoadError("Failed to load teams.");

    teams.next = design;
    const release = await holdTryAgain("Failed to load teams.", members);
    expect(table().getByText("Design")).toBeTruthy();
    expect(table().queryByText("Ada")).toBeNull();

    release(adaInDesign());
    expect(await table().findByText("Ada")).toBeTruthy();
    expect(loadError("Failed to load teams.").text).toBeUndefined();
    expect([teams.count, members.count]).toEqual([4, 4]);
  });
});

describe("teams page when the step-up asks for a password", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-532 7.a asks once, and a change that is stale again is shown and not asked for again", async () => {
    const state = brain({ postTeam: stale });
    renderAt("/admin/teams", createBrainApi());
    const dialog = await askForPassword();
    confirm(dialog);

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("sign in again"));
    // The dialog closed after the password was taken.
    await waitFor(() => expect(screen.queryByRole("dialog", dialogName)).toBeNull());
    expect(state.bodies["POST /api/session/verify/password"]).toEqual([{ password: "correct horse" }]);
    expect(state.bodies["POST /api/teams"]).toEqual([{ name: "Platform" }, { name: "Platform" }]);
    expect(state.log.filter((line) => line === "POST /api/passkeys/step-up/options")).toHaveLength(1);
  });

  it("UPM-532 10.a goes to sign in and keeps this page for the way back when the session is gone", async () => {
    const state = brain({ verify: () => Response.json({ error: "unauthorized" }, { status: 401 }) });
    const history = renderAt("/admin/teams", createBrainApi());
    const dialog = await askForPassword();
    confirm(dialog);

    await waitFor(() => expect(history.location.pathname).toBe("/login"));
    expect(sessionStorage.getItem("upmo.return")).toBe("/admin/teams");
    expect(state.bodies["POST /api/teams"]).toHaveLength(1);
  });

  it("UPM-532 10.b starts in the password field and keeps Confirm password disabled until there is a password", async () => {
    const state = brain();
    renderAt("/admin/teams", createBrainApi());
    const dialog = await askForPassword();
    const field = within(dialog).getByLabelText("Password");
    const button = within(dialog).getByRole("button", { name: "Confirm password" }) as HTMLButtonElement;
    expect(document.activeElement).toBe(field);
    expect(button.disabled).toBe(true);

    fireEvent.change(field, { target: { value: "correct horse" } });
    expect(button.disabled).toBe(false);
    expect(within(dialog).queryByRole("alert")).toBeNull();
    expect(state.bodies["POST /api/session/verify/password"]).toBeUndefined();
  });

  it.each([
    [
      "a wrong password",
      () => Response.json({ error: "Email or password is wrong" }, { status: 401 }),
      "That password is wrong.",
    ],
    ["too many tries", () => Response.json({ error: "slow down" }, { status: 429 }), "Too many tries. Wait a minute, then try again."],
    ["a worker that is down", () => Response.json({ error: "try again" }, { status: 503 }), "Try again."],
    ["no connection", () => Promise.reject(new TypeError("Failed to fetch")), "Upmo can't reach the server. Try again."],
    ["a 403 that is not use passkey", () => Response.json({ error: "sso required" }, { status: 403 }), "Try again."],
  ])("UPM-532 10.b keeps the dialog open on %s and shows why in the dialog", async (answer, verify, sentence) => {
    const state = brain({ verify });
    renderAt("/admin/teams", createBrainApi());
    const dialog = await askForPassword();
    confirm(dialog);

    expect((await within(dialog).findByRole("alert")).textContent).toBe(sentence);
    expect((within(dialog).getByLabelText("Password") as HTMLInputElement).value).toBe(answer === "a wrong password" ? "" : "correct horse");
    expect(state.bodies["POST /api/session/verify/password"]).toEqual([{ password: "correct horse" }]);
    expect(state.bodies["POST /api/teams"]).toHaveLength(1);
  });

  it("UPM-532 10.b sends the password when Enter is pressed in the field", async () => {
    const state = brain();
    renderAt("/admin/teams", createBrainApi());
    const dialog = await askForPassword();
    fireEvent.change(within(dialog).getByLabelText("Password"), { target: { value: "correct horse" } });
    fireEvent.keyDown(within(dialog).getByLabelText("Password"), { key: "Enter" });

    await waitFor(() => expect(state.bodies["POST /api/teams"]).toHaveLength(2));
    await waitFor(() => expect(toaster().textContent).toContain("Team created."));
    expect(state.bodies["POST /api/session/verify/password"]).toEqual([{ password: "correct horse" }]);
    await waitFor(() => expect(screen.queryByRole("dialog", dialogName)).toBeNull());
  });

  it.each([
    ["Escape", (dialog: HTMLElement) => fireEvent.keyDown(within(dialog).getByLabelText("Password"), { key: "Escape" })],
    ["Cancel", (dialog: HTMLElement) => fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }))],
  ])("UPM-532 10.b closes on %s, changes nothing and returns focus to the button that opened it", async (_how, close) => {
    const state = brain();
    renderAt("/admin/teams", createBrainApi());
    const newTeam = await screen.findByRole("button", { name: "New team" });
    // The button is disabled until there is a name, and a disabled button takes no focus.
    fireEvent.change(screen.getByLabelText("Team name"), { target: { value: "Platform" } });
    newTeam.focus();
    expect(document.activeElement).toBe(newTeam);
    fireEvent.click(newTeam);
    const dialog = await screen.findByRole("dialog", dialogName);
    close(dialog);

    await waitFor(() => expect(screen.queryByRole("dialog", dialogName)).toBeNull());
    expect(screen.getByRole("alert").textContent).toBe("Nothing was changed.");
    await waitFor(() => expect(document.activeElement).toBe(newTeam));
    expect((screen.getByLabelText("Team name") as HTMLInputElement).value).toBe("Platform");
    expect(state.bodies["POST /api/teams"]).toHaveLength(1);
    expect(state.bodies["POST /api/session/verify/password"]).toBeUndefined();
  });

  it("UPM-532 10.b closes on a passkey added meanwhile and the page says to use it", async () => {
    const state = brain({ verify: () => Response.json({ error: "use passkey" }, { status: 403 }) });
    renderAt("/admin/teams", createBrainApi());
    const dialog = await askForPassword();
    confirm(dialog);

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("This account has a passkey now. Try again to use it."));
    await waitFor(() => expect(screen.queryByRole("dialog", dialogName)).toBeNull());
    expect(state.bodies["POST /api/teams"]).toHaveLength(1);
  });
});

/** The reads every live shell makes: ada as Owner, and the workspace name. */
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
  if (path.endsWith("/api/workspace")) return Response.json({ name: "Northwind" });
  return undefined;
}
