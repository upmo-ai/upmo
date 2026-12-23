import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, configure, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { StrictMode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

// The first findBy after a route render waits on a lazy chunk and a fetch. The 1000ms default
// is too short on a loaded machine (UPM-384); this stays under the 5000ms test timeout.
configure({ asyncUtilTimeout: 4000 });

type Call = { method: string; path: string; body: Record<string, unknown> | undefined; search: string };

const CALLBACK = "/settings/providers/openrouter/callback";
const START = "/api/providers/openrouter/start";
const FINISH = "/api/providers/openrouter/finish";
const ENTRY = "upmo.openrouter.s1";
const FAILED = "OpenRouter did not connect. Try again.";
const authUrl =
  "https://openrouter.ai/auth?callback_url=http%3A%2F%2Flocalhost%3A5173%2Fsettings%2Fproviders%2Fopenrouter%2Fcallback%3Fstate%3Ds1&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256";

// The vendors the brain offers, with OpenRouter among them.
const vendors = [
  { key: "openai", name: "OpenAI", adapter: "openai_compat", default_base_url: "https://api.openai.com", suggested_plan: "metered" },
  { key: "openrouter", name: "OpenRouter", adapter: "openai_compat", default_base_url: "https://openrouter.ai/api", suggested_plan: "metered" },
];

// A shared OpenRouter account as the brain sends it after a finish.
const connected = {
  id: "made-1",
  provider: "openrouter",
  name: "Team OpenRouter",
  adapter: "openai_compat",
  plan_kind: "metered",
  base_url: "https://openrouter.ai/api",
  status: "Not connected",
  models: [],
  usable: false,
  usable_models: [],
  visibility: "team",
  team_ids: ["finance"],
  team_names: ["Finance"],
  can_manage: true,
  can_use: true,
  is_owner: true,
};

/**
 * A brain that answers the provider routes the way the real ones do and
 * records every request, with the address bar's query at that moment. A start
 * answer can be held, to see what the form does while it waits.
 */
function brain(
  options: {
    accounts?: object[];
    canShare?: boolean;
    start?: () => Promise<Response>;
    finish?: () => Response;
    test?: () => Response;
  } = {},
) {
  const calls: Call[] = [];
  const fetcher = vi.fn<typeof fetch>(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    const body =
      typeof init?.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : undefined;
    calls.push({ method, path, body, search: window.location.search });

    if (path === "/api/session" && method === "GET") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
    if (path === "/api/tasks" && method === "GET") return Response.json([]);
    if (path === "/api/providers/sharing") return Response.json({ can_share: options.canShare ?? false });
    if (path === "/api/teams") return Response.json([{ id: "finance", name: "Finance" }]);
    if (path === "/api/providers/vendors") return Response.json(vendors);
    if (path.startsWith("/api/providers/catalog?")) return Response.json([]);
    if (path === START && method === "POST") return options.start?.() ?? Response.json({ auth_url: authUrl, state: "s1" });
    if (path === FINISH && method === "POST") return options.finish?.() ?? Response.json(connected, { status: 201 });
    if (path === "/api/providers/test" && method === "POST") return options.test?.() ?? Response.json({ ok: true, models: [] });
    if (path === "/api/providers" && method === "GET") return Response.json(options.accounts ?? []);
    return shellRead(String(input)) ?? new Response(null, { status: 404 });
  });
  return { fetcher, calls };
}

function renderAt(path: string) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
    </AppProviders>,
  );
  return history;
}

function click(element: HTMLElement) {
  act(() => {
    element.click();
  });
}

function clickButton(name: string) {
  click(screen.getByRole("button", { name }));
}

async function continueTo(expected: string | RegExp) {
  clickButton("Continue");
  expect(await screen.findByText(expected)).toBeTruthy();
}

function isDisabled(element: HTMLElement) {
  return element.getAttribute("disabled") !== null;
}

function writes(calls: Call[]) {
  return calls.filter((call) => call.method !== "GET" && call.path.startsWith("/api/providers"));
}

// Opens the credentials step of a new OpenRouter account, where its sign-in starts.
async function openOpenRouter() {
  renderAt("/settings/providers/new");
  click(await screen.findByRole("button", { name: "OpenRouter" }));
  await continueTo(/OpenRouter Credentials & Plan/);
  fireEvent.change(screen.getByLabelText(/Provider display name/), { target: { value: "My OpenRouter" } });
}

// jsdom cannot leave the page, so leaving is a mock that records where the browser goes.
function leaving() {
  const assign = vi.fn<(url: string) => void>();
  vi.stubGlobal("location", { ...window.location, assign });
  return assign;
}

// The form's choices as the callback page must find them, under the state s1.
function savedForm(): unknown {
  return JSON.parse(sessionStorage.getItem(ENTRY) ?? "null");
}

// Opens the callback page the way OpenRouter returns the browser to it.
function openCallback(query: string) {
  window.history.replaceState(null, "", `${CALLBACK}${query}`);
  return renderAt(`${CALLBACK}${query}`);
}

function againLink() {
  return screen.getByRole("link", { name: "Start again" });
}

describe("connect OpenRouter", () => {
  beforeEach(() => {
    sessionStorage.clear();
    window.history.replaceState(null, "", "/");
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("shows Connect with OpenRouter only for a new OpenRouter provider", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    await openOpenRouter();
    expect(screen.getByRole("button", { name: "Connect with OpenRouter" })).toBeTruthy();

    // Another vendor takes a pasted key.
    clickButton("Back");
    clickButton("OpenAI");
    await continueTo(/OpenAI Credentials & Plan/);
    expect(screen.queryByRole("button", { name: "Connect with OpenRouter" })).toBeNull();

    // A saved OpenRouter account has its key already.
    vi.stubGlobal("fetch", brain({ accounts: [connected] }).fetcher);
    cleanup();
    renderAt("/settings/providers/made-1/edit");
    expect(await screen.findByText(/OpenRouter Credentials & Plan/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Connect with OpenRouter" })).toBeNull();
  });

  it("connects OpenRouter without a pasted key", async () => {
    leaving();
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    await openOpenRouter();
    const connect = screen.getByRole("button", { name: "Connect with OpenRouter" });

    // No key, no test and no model yet: Continue waits for them, Connect needs none.
    expect(screen.getByLabelText(/^API Key/)).toHaveProperty("value", "");
    expect(isDisabled(screen.getByRole("button", { name: "Continue" }))).toBe(true);
    expect(isDisabled(connect)).toBe(false);

    // The name is the one choice it still needs.
    fireEvent.change(screen.getByLabelText(/Provider display name/), { target: { value: "   " } });
    expect(isDisabled(connect)).toBe(true);
    fireEvent.change(screen.getByLabelText(/Provider display name/), { target: { value: "My OpenRouter" } });
    expect(isDisabled(connect)).toBe(false);

    click(connect);
    await waitFor(() => {
      expect(writes(calls).map((call) => [call.method, call.path, call.body])).toEqual([["POST", START, undefined]]);
    });
  });

  it("starts the OpenRouter sign-in with the form values", async () => {
    let release: () => void = () => {};
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    const assign = leaving();
    const { fetcher, calls } = brain({
      start: async () => {
        await held;
        return Response.json({ auth_url: authUrl, state: "s1" });
      },
    });
    vi.stubGlobal("fetch", fetcher);
    await openOpenRouter();
    const connect = screen.getByRole("button", { name: "Connect with OpenRouter" });

    // Busy while the start runs, so a second click starts nothing more.
    click(connect);
    await waitFor(() => {
      expect(writes(calls)).toHaveLength(1);
    });
    expect(isDisabled(connect)).toBe(true);
    click(connect);
    expect(writes(calls)).toHaveLength(1);

    release();
    await waitFor(() => {
      expect(assign).toHaveBeenCalledWith(authUrl);
    });
    expect(savedForm()).toEqual({ name: "My OpenRouter", visibility: "private", team_ids: [] });
    expect(sessionStorage.length).toBe(1);

    // A person who may share sends who the account is for, with its teams.
    cleanup();
    sessionStorage.clear();
    vi.stubGlobal("fetch", brain({ canShare: true }).fetcher);
    await openOpenRouter();
    click(screen.getByRole("radio", { name: /^Teams/ }));
    const shared = screen.getByRole("button", { name: "Connect with OpenRouter" });
    expect(isDisabled(shared)).toBe(true);
    click(await screen.findByRole("checkbox", { name: "Share with Finance" }));
    expect(isDisabled(shared)).toBe(false);
    click(shared);
    await waitFor(() => {
      expect(assign).toHaveBeenCalledTimes(2);
    });
    expect(savedForm()).toEqual({ name: "My OpenRouter", visibility: "team", team_ids: ["finance"] });
    expect(sessionStorage.length).toBe(1);
  });

  it("finishes the OpenRouter sign-in", async () => {
    const { fetcher, calls } = brain({ accounts: [connected] });
    vi.stubGlobal("fetch", fetcher);
    sessionStorage.setItem(ENTRY, JSON.stringify({ name: "Team OpenRouter", visibility: "team", team_ids: ["finance"] }));
    const history = openCallback("?state=s1&code=c1");

    // The code and state are out of the address bar before the finish is sent, with the form's choices.
    await waitFor(() => {
      expect(calls.some((call) => call.path === FINISH)).toBe(true);
    });
    const finish = calls.find((call) => call.path === FINISH);
    expect(finish?.method).toBe("POST");
    expect(finish?.search).toBe("");
    expect(finish?.body).toEqual({ state: "s1", code: "c1", name: "Team OpenRouter", visibility: "team", team_ids: ["finance"] });
    expect(window.location.pathname + window.location.search).toBe(CALLBACK);
    expect(sessionStorage.getItem(ENTRY)).toBeNull();

    // The new account is tested once by id, then its edit page opens to pick its models.
    await waitFor(() => {
      expect(history.location.pathname).toBe("/settings/providers/made-1/edit");
    });
    const order = calls.map((call) => call.path);
    expect(order.indexOf(FINISH)).toBeLessThan(order.indexOf("/api/providers/test"));
    expect(order.indexOf("/api/providers/test")).toBeLessThan(order.lastIndexOf("/api/providers"));
    expect(calls.find((call) => call.path === "/api/providers/test")?.body).toEqual({ provider: "openrouter", id: "made-1" });
    expect(await screen.findByText("OpenRouter Credentials & Plan")).toBeTruthy();
  });

  it("UPM-540 shows the key test's failure once on the edit page", async () => {
    const { fetcher } = brain({
      accounts: [connected],
      test: () => Response.json({ ok: false, error: "OpenRouter refused the key." }),
    });
    vi.stubGlobal("fetch", fetcher);
    sessionStorage.setItem(ENTRY, JSON.stringify({ name: "Team OpenRouter", visibility: "team", team_ids: ["finance"] }));
    const history = openCallback("?state=s1&code=c1");

    await waitFor(() => {
      expect(history.location.pathname).toBe("/settings/providers/made-1/edit");
    });
    expect(await screen.findByText("OpenRouter refused the key.")).toBeTruthy();
    // One shot: read once, then gone, so a later visit starts untested.
    expect(sessionStorage.getItem("upmo.openrouter.test.made-1")).toBeNull();
    cleanup();

    renderAt("/settings/providers/made-1/edit");
    expect(await screen.findByText("OpenRouter Credentials & Plan")).toBeTruthy();
    expect(screen.queryByText("OpenRouter refused the key.")).toBeNull();
  });

  it("finishes the OpenRouter sign-in once in StrictMode", async () => {
    const { fetcher, calls } = brain({ accounts: [connected] });
    vi.stubGlobal("fetch", fetcher);
    sessionStorage.setItem(ENTRY, JSON.stringify({ name: "Team OpenRouter", visibility: "team", team_ids: ["finance"] }));
    window.history.replaceState(null, "", `${CALLBACK}?state=s1&code=c1`);
    const history = createMemoryHistory({ initialEntries: [`${CALLBACK}?state=s1&code=c1`] });
    render(
      <StrictMode>
        <AppProviders>
          <App history={history} client={createBrainApi()} />
        </AppProviders>
      </StrictMode>,
    );

    await waitFor(() => {
      expect(history.location.pathname).toBe("/settings/providers/made-1/edit");
    });
    expect(calls.filter((call) => call.path === FINISH)).toHaveLength(1);
    expect(screen.queryByText(FAILED)).toBeNull();
  });

  it("shows an error when OpenRouter sends no code", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    sessionStorage.setItem(ENTRY, JSON.stringify({ name: "My OpenRouter", visibility: "private", team_ids: [] }));
    openCallback("?state=s1");

    expect(await screen.findByText(FAILED)).toBeTruthy();
    expect(againLink().getAttribute("href")).toBe("/settings/providers/new");
    expect(writes(calls)).toEqual([]);
    expect(window.location.search).toBe("");
    // The saved form goes with the sign-in it belonged to.
    expect(sessionStorage.length).toBe(0);
  });

  it("shows an error when the key exchange fails", async () => {
    const { fetcher, calls } = brain({
      finish: () => Response.json({ error: "OpenRouter did not issue a key. Start again." }, { status: 502 }),
    });
    vi.stubGlobal("fetch", fetcher);
    sessionStorage.setItem(ENTRY, JSON.stringify({ name: "My OpenRouter", visibility: "private", team_ids: [] }));
    openCallback("?state=s1&code=c1");

    expect(await screen.findByText(FAILED)).toBeTruthy();
    expect(againLink().getAttribute("href")).toBe("/settings/providers/new");
    // The page keeps to its one sentence.
    expect(screen.queryByText(/did not issue a key/)).toBeNull();
    expect(writes(calls).map((call) => call.path)).toEqual([FINISH]);
    expect(sessionStorage.length).toBe(0);
  });

  it("shows an error when the saved form is missing", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    openCallback("?state=s1&code=c1");

    expect(await screen.findByText(FAILED)).toBeTruthy();
    expect(againLink().getAttribute("href")).toBe("/settings/providers/new");

    // The same for an entry that is not the form's JSON.
    cleanup();
    sessionStorage.setItem(ENTRY, "{not json");
    openCallback("?state=s1&code=c1");
    expect(await screen.findByText(FAILED)).toBeTruthy();
    expect(writes(calls)).toEqual([]);
    expect(window.location.search).toBe("");
    expect(sessionStorage.length).toBe(0);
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
