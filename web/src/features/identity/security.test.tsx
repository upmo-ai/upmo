import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { failThenRecover, failingRead } from "../../test/failing-read";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import { isSigningOut } from "../knowledge/clip";
import { lastPasskeyReason, lastPasswordReason } from "./rules";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
}

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(toaster().textContent).toContain(text));
}

describe("security", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("refuses to remove the last passkey or the last password", async () => {
    renderAt("/security");
    expect(await screen.findByRole("heading", { level: 1, name: "Security" })).toBeTruthy();
    expect(await screen.findByText("Laptop")).toBeTruthy();
    expect(screen.getByText(/Added/)).toBeTruthy();
    expect(screen.getByText(/Last used/)).toBeTruthy();

    const passkeyItem = screen.getByText("Laptop").closest("li")!;
    const remove = within(passkeyItem).getByRole("button", { name: "Remove" });
    expect(remove.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getByText(lastPasskeyReason)).toBeTruthy();
    act(() => {
      remove.click();
    });
    expect(screen.queryByRole("dialog")).toBeNull();

    act(() => {
      screen.getByRole("button", { name: "Set password" }).click();
    });
    const setDialog = await screen.findByRole("dialog");
    fireEvent.change(within(setDialog).getByLabelText("New password"), {
      target: { value: "correct horse battery" },
    });
    act(() => {
      within(setDialog).getByRole("button", { name: "Set password" }).click();
    });
    await waitFor(() => {
      expect(within(passkeyItem).getByRole("button", { name: "Remove" }).getAttribute("aria-disabled")).toBeNull();
    });
    await toastSays("Password saved.");
    expect(screen.queryByText(lastPasskeyReason)).toBeNull();

    act(() => {
      within(passkeyItem).getByRole("button", { name: "Remove" }).click();
    });
    const removeDialog = await screen.findByRole("dialog", { name: "Remove the Laptop passkey?" });
    act(() => {
      within(removeDialog).getByRole("button", { name: "Remove passkey" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByText("Laptop")).toBeNull();
    });
    await toastSays("Passkey removed.");

    const removePassword = screen.getByRole("button", { name: "Remove password" }) as HTMLButtonElement;
    expect(removePassword.disabled).toBe(true);
    expect(screen.getByText(lastPasswordReason)).toBeTruthy();
  });

  it("adds a passkey after the confirm step and renames it", async () => {
    renderAt("/security");
    expect(await screen.findByText("Laptop")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Add passkey" }).click();
    });
    expect(screen.getByText("Confirm this passkey to finish adding it.")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Passkey name"), { target: { value: "Phone" } });
    act(() => {
      screen.getByRole("button", { name: "Confirm passkey" }).click();
    });
    expect(await screen.findByText("Phone")).toBeTruthy();
    await toastSays("Passkey added.");

    const phoneItem = (await screen.findByText("Phone")).closest("li")!;
    act(() => {
      within(phoneItem).getByRole("button", { name: "Edit" }).click();
    });
    fireEvent.change(screen.getByLabelText("New name for Phone"), { target: { value: "Pocket" } });
    act(() => {
      screen.getByRole("button", { name: "Save name" }).click();
    });
    expect(await screen.findByText("Pocket")).toBeTruthy();
    await toastSays("Passkey renamed.");
  });

  it("UPM-600 says when the password is removed", async () => {
    renderAt("/security");
    expect(await screen.findByText("Laptop")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Set password" }));
    const setDialog = await screen.findByRole("dialog", { name: "Set a password?" });
    fireEvent.change(within(setDialog).getByLabelText("New password"), { target: { value: "correct horse battery" } });
    fireEvent.click(within(setDialog).getByRole("button", { name: "Set password" }));
    await toastSays("Password saved.");

    fireEvent.click(await screen.findByRole("button", { name: "Remove password" }));
    const removeDialog = await screen.findByRole("dialog", { name: "Remove your password?" });
    fireEvent.click(within(removeDialog).getByRole("button", { name: "Remove password" }));
    await toastSays("Password removed.");
    expect(await screen.findByText("No password is set.")).toBeTruthy();
  });

  it("returns passkey copies and keeps the last way to sign in", async () => {
    const api = createStubApi();
    const listed = await api.passkeys.list();
    listed[0]!.name = "Mutated";
    expect((await api.passkeys.list())[0]?.name).toBe("Laptop");
    await expect(api.passkeys.remove("pk-laptop")).rejects.toThrow(lastPasskeyReason);
    await api.password.set();
    await api.passkeys.remove("pk-laptop");
    await expect(api.password.remove()).rejects.toThrow(lastPasswordReason);
  });

  it("a passkey rename refetches passkeys only", async () => {
    let passkeyListCalls = 0;
    let sessionCalls = 0;

    const base = createStubApi();
    const client: ApiClient = {
      ...base,
      session: {
        async get() {
          sessionCalls += 1;
          return base.session.get();
        },
      },
      me: {
        ...base.me,
        async current() {
          sessionCalls += 1;
          return base.me.current();
        },
      },
      passkeys: {
        ...base.passkeys,
        async list() {
          passkeyListCalls += 1;
          return base.passkeys.list();
        },
      },
    };

    const history = createMemoryHistory({ initialEntries: ["/security"] });
    render(
      <AppProviders>
        <App history={history} client={client} />
      </AppProviders>,
    );

    expect(await screen.findByText("Laptop")).toBeTruthy();
    const initialPasskeyListCalls = passkeyListCalls;
    const initialSessionCalls = sessionCalls;

    act(() => {
      screen.getByRole("button", { name: "Edit" }).click();
    });
    fireEvent.change(screen.getByLabelText("New name for Laptop"), { target: { value: "Desktop" } });
    act(() => {
      screen.getByRole("button", { name: "Save name" }).click();
    });

    expect(await screen.findByText("Desktop")).toBeTruthy();
    expect(passkeyListCalls).toBe(initialPasskeyListCalls + 1);
    expect(sessionCalls).toBe(initialSessionCalls);
  });

  it("UPM-593 the sample passkeys error has no Try again", async () => {
    const base = createStubApi();
    renderAt("/security", {
      ...base,
      passkeys: { ...base.passkeys, list: () => Promise.reject(new Error("Failed to load passkeys.")) },
    });
    const message = await screen.findByText("Failed to load passkeys.", undefined, { timeout: 3000 });
    const alert = message.closest<HTMLElement>('[role="alert"]')!;
    expect(alert.textContent).toBe("Failed to load passkeys.");
    expect(within(alert).queryByRole("button")).toBeNull();
  });
});

const refusedSentence = "That passkey was not accepted. Use a passkey saved for this account.";

// A brain with one passkey on a stale session: the passkey changes answer
// "sign in again" and the step-up finish refuses the passkey with 401.
function stubRefusedStepUp() {
  vi.stubGlobal("PublicKeyCredential", {
    parseRequestOptionsFromJSON: (value: unknown) => value,
    parseCreationOptionsFromJSON: (value: unknown) => value,
  });
  const { platform, userAgent } = navigator;
  const get = vi.fn<() => Promise<unknown>>(async () => ({ toJSON: () => ({ id: "cred-1" }) }));
  vi.stubGlobal("navigator", { platform, userAgent, credentials: { get, create: get } });
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input, init) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (path === "/api/passkeys" && method === "GET") {
        return Response.json([{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }]);
      }
      if (path === "/api/sessions") return Response.json([]);
      if (path === "/api/session") {
        return Response.json({ user_id: "ada", has_password: false, sign_in_method: "passkey", passkey_count: 1 });
      }
      if (path === "/api/passkeys/step-up/options") return Response.json({ publicKey: {} });
      if (path === "/api/passkeys/step-up/finish") return Response.json({ error: "unauthorized" }, { status: 401 });
      if (path === "/api/passkeys/pk-1" || path === "/api/passkeys/options") {
        return Response.json({ error: "sign in again" }, { status: 403 });
      }
      return shellRead(String(input)) ?? new Response(null, { status: 404 });
    }),
  );
  return get;
}

function renderLive() {
  const history = createMemoryHistory({ initialEntries: ["/security"] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
    </AppProviders>,
  );
}

describe("security on the brain, when step-up refuses the passkey", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("says the passkey was not accepted when a rename's step-up is refused", async () => {
    const get = stubRefusedStepUp();
    renderLive();
    // The brain's passkey, not the sample one, so the page is on the live path.
    const item = (await screen.findByText("Desk key")).closest("li")!;
    act(() => {
      within(item).getByRole("button", { name: "Edit" }).click();
    });
    fireEvent.change(screen.getByLabelText("New name for Desk key"), { target: { value: "Desk" } });
    act(() => {
      screen.getByRole("button", { name: "Save name" }).click();
    });
    expect(await screen.findByText(refusedSentence)).toBeTruthy();
    expect(get).toHaveBeenCalledTimes(1);
  });

  it("says the passkey was not accepted when adding a passkey on a stale session", async () => {
    const get = stubRefusedStepUp();
    renderLive();
    expect(await screen.findByText("Desk key")).toBeTruthy();
    const section = screen.getByRole("list", { name: "Passkeys" }).parentElement!;
    act(() => {
      within(section).getByRole("button", { name: "Add passkey" }).click();
    });
    expect(await screen.findByText(refusedSentence)).toBeTruthy();
    expect(screen.queryByText("Try again.")).toBeNull();
    expect(get).toHaveBeenCalledTimes(1);
  });
});

describe("UPM-540 security on a browser without passkey support", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("says the browser does not support passkeys when adding one", async () => {
    // No parseCreationOptionsFromJSON: passkeys.ts throws "unsupported" before any prompt.
    vi.stubGlobal("PublicKeyCredential", {});
    const create = vi.fn<() => Promise<unknown>>();
    const { platform, userAgent } = navigator;
    vi.stubGlobal("navigator", { platform, userAgent, credentials: { create, get: create } });
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const path = String(input);
        const method = init?.method ?? "GET";
        if (path === "/api/passkeys" && method === "GET") {
          return Response.json([{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }]);
        }
        if (path === "/api/sessions") return Response.json([]);
        if (path === "/api/session") {
          return Response.json({ user_id: "ada", has_password: false, sign_in_method: "passkey", passkey_count: 1 });
        }
        if (path === "/api/passkeys/options") return Response.json({ publicKey: {} });
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    renderLive();
    expect(await screen.findByText("Desk key")).toBeTruthy();
    const section = screen.getByRole("list", { name: "Passkeys" }).parentElement!;
    act(() => {
      within(section).getByRole("button", { name: "Add passkey" }).click();
    });
    expect(await screen.findByText("This browser does not support passkeys.")).toBeTruthy();
    expect(screen.queryByText("Try again.")).toBeNull();
    expect(create).not.toHaveBeenCalled();
  });
});

describe("security on the brain, when a read fails", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-498 shows the error and Try again when the brain cannot list passkeys, never the sample passkey", async () => {
    let reads = 0;
    let failing = true;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const path = String(input);
        if (path === "/api/passkeys" && (init?.method ?? "GET") === "GET") {
          reads += 1;
          if (failing) return Response.json({ error: "internal" }, { status: 500 });
          return Response.json([{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }]);
        }
        if (path === "/api/sessions") return Response.json([]);
        if (path === "/api/session") {
          return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey", passkey_count: 1 });
        }
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    renderLive();

    expect(await screen.findByText("Failed to load passkeys.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(screen.queryByText("Laptop")).toBeNull();
    expect(screen.queryByRole("list", { name: "Passkeys" })).toBeNull();
    // The first read and two retries on a 500.
    expect(reads).toBe(3);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Desk key")).toBeTruthy();
    expect(screen.queryByText("Failed to load passkeys.")).toBeNull();
    expect(reads).toBe(4);
  });

  it("UPM-593 keeps the passkeys error while Try again reads", async () => {
    const read = failingRead();
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const path = String(input);
        if (path === "/api/passkeys") return read.answer();
        if (path === "/api/sessions") return Response.json([]);
        if (path === "/api/session") {
          return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey", passkey_count: 1 });
        }
        return shellRead(path) ?? new Response(null, { status: 404 });
      }),
    );
    const deskKey = () => Response.json([{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }]);
    renderLive();

    await failThenRecover("Failed to load passkeys.", read, deskKey, () => {
      expect(screen.queryByRole("list", { name: "Passkeys" })).toBeNull();
      for (const name of ["Passkeys", "Sessions", "Password"]) {
        expect(screen.queryByRole("heading", { level: 2, name })).toBeNull();
      }
    });
    expect(await screen.findByText("Desk key")).toBeTruthy();
    expect(screen.getByRole("heading", { level: 2, name: "Password" })).toBeTruthy();
  });
});

describe("security on the brain, ending sessions", () => {
  type Answer = () => Response | Promise<Response>;
  const sessions = [
    { id: "s-this", user_agent: "Firefox", signed_in_at: "2026-12-20T09:00:00Z", current: true },
    { id: "s-phone", user_agent: "Phone", signed_in_at: "2026-12-21T09:00:00Z", current: false },
  ];

  // A brain for ada with two sessions. ends answers DELETE /api/sessions/{id}, all answers DELETE /api/sessions.
  // Once this device's session is over, every read answers 401 unauthorized until a password sign-in, as the brain does.
  // tasks, when given, answers GET /api/tasks, the shell's poll.
  function stubSessions(answers: { ends?: Answer; all?: Answer; tasks?: () => Promise<Response> }) {
    let signedOut = false;
    const fetcher = vi.fn<typeof fetch>(async (input, init) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (path === "/api/sign-in/password" && method === "POST") {
        signedOut = false;
        return Response.json({ offer_passkey: false });
      }
      if (path === "/api/tasks" && method === "GET" && answers.tasks) return answers.tasks();
      if (path === "/api/sessions" && method === "DELETE") {
        const response = await (answers.all ?? (() => new Response(null, { status: 204 })))();
        signedOut ||= response.ok || response.status === 401;
        return response;
      }
      if (path.startsWith("/api/sessions/") && method === "DELETE") {
        const response = await (answers.ends ?? (() => new Response(null, { status: 204 })))();
        signedOut ||= (response.ok && path === "/api/sessions/s-this") || response.status === 401;
        return response;
      }
      if (signedOut) return Response.json({ error: "unauthorized" }, { status: 401 });
      if (path === "/api/passkeys" && method === "GET") {
        return Response.json([{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }]);
      }
      if (path === "/api/sessions") return Response.json(sessions);
      if (path === "/api/session") {
        return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey", passkey_count: 1 });
      }
      return shellRead(path) ?? new Response(null, { status: 404 });
    });
    vi.stubGlobal("fetch", fetcher);
    return fetcher;
  }

  function renderSecurity() {
    const history = createMemoryHistory({ initialEntries: ["/security"] });
    render(
      <AppProviders>
        <App history={history} client={createBrainApi()} />
      </AppProviders>,
    );
    return history;
  }

  function deletes(fetcher: ReturnType<typeof stubSessions>) {
    return fetcher.mock.calls
      .filter(([, init]) => init?.method === "DELETE")
      .map(([path]) => String(path));
  }

  async function sessionRow(name: string) {
    const list = await screen.findByRole("list", { name: "Sessions" });
    return within(list).getByText(name).closest("li")!;
  }

  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it.each([
    ["this session is logged out", "This session", () => new Response(null, { status: 204 })],
    ["logging out a session answers 401", "Phone", () => Response.json({ error: "unauthorized" }, { status: 401 })],
    ["Log out everywhere succeeds", null, () => new Response(null, { status: 204 })],
  ] as const)("UPM-535 keeps no return page when %s, so signing back in lands on Home", async (_name, row, answer) => {
    stubSessions(row === null ? { all: answer } : { ends: answer });
    const history = renderSecurity();
    if (row === null) {
      await screen.findByRole("list", { name: "Sessions" });
      fireEvent.click(screen.getByRole("button", { name: "Log out everywhere" }));
      const dialog = await screen.findByRole("dialog", { name: "Log out everywhere?" });
      fireEvent.click(within(dialog).getByRole("button", { name: "Log out everywhere" }));
    } else {
      fireEvent.click(within(await sessionRow(row)).getByRole("button", { name: "Log out" }));
    }
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(history.location.pathname).toBe("/login");
    // Any read that was still on its way answers 401 now; give it the time to land.
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(document.body.textContent).not.toContain("Session ended.");
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    fireEvent.click(screen.getByRole("button", { name: /^Log in$/ }));
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
  });

  /** A gate: answers stay pending until open. */
  function gate() {
    let open!: () => void;
    const opened = new Promise<void>((resolve) => {
      open = resolve;
    });
    return { opened, open };
  }

  /**
   * Holds the first GET /api/tasks and the DELETE, clicks the row's Log out (or Log out everywhere when row is null),
   * then lets the held poll answer 401 while the DELETE is still on its way. The DELETE answers `answer` on release.
   */
  async function endAcrossHeldPoll(row: string | null, answer: () => Response) {
    const poll = gate();
    const ending = gate();
    let polled = false;
    const held = () => ending.opened.then(answer);
    const fetcher = stubSessions({
      ...(row === null ? { all: held } : { ends: held }),
      tasks: () =>
        polled
          ? Promise.resolve(Response.json([]))
          : ((polled = true), poll.opened.then(() => Response.json({ error: "unauthorized" }, { status: 401 }))),
    });
    const history = renderSecurity();
    if (row === null) {
      await screen.findByRole("list", { name: "Sessions" });
      fireEvent.click(screen.getByRole("button", { name: "Log out everywhere" }));
      const dialog = await screen.findByRole("dialog", { name: "Log out everywhere?" });
      fireEvent.click(within(dialog).getByRole("button", { name: "Log out everywhere" }));
    } else {
      fireEvent.click(within(await sessionRow(row)).getByRole("button", { name: "Log out" }));
    }
    expect(polled).toBe(true);
    await waitFor(() => {
      expect(deletes(fetcher)).toHaveLength(1);
    });
    poll.open();
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    return { history, release: ending.open };
  }

  it.each([
    ["this session is logged out", "This session"],
    ["Log out everywhere succeeds", null],
  ] as const)("UPM-535 a poll answering 401 while %s keeps no return page, so signing back in lands on Home", async (_name, row) => {
    const { history, release } = await endAcrossHeldPoll(row, () => new Response(null, { status: 204 }));
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    release();
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
    expect(isSigningOut()).toBe(false);

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    fireEvent.click(screen.getByRole("button", { name: /^Log in$/ }));
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
  });

  it.each([
    ["this session", "This session", "Could not log out that session. Try again."],
    ["everywhere", null, "Could not log out everywhere. Try again."],
  ] as const)("UPM-535 a poll answering 401 before logging out %s fails still shows the error", async (_name, row, message) => {
    const { history, release } = await endAcrossHeldPoll(row, () => Response.json({ error: "sessions" }, { status: 500 }));
    release();
    expect((await screen.findByRole("alert")).textContent).toBe(message);
    expect(history.location.pathname).toBe("/security");
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    expect(isSigningOut()).toBe(false);
  });

  it("UPM-600 logging out another session says Session ended.", async () => {
    const fetcher = stubSessions({});
    const history = renderSecurity();
    fireEvent.click(within(await sessionRow("Phone")).getByRole("button", { name: "Log out" }));
    await toastSays("Session ended.");
    expect(history.location.pathname).toBe("/security");
    expect(deletes(fetcher)).toEqual(["/api/sessions/s-phone"]);
  });

  it("UPM-535 shows an error and keeps the list when a session cannot be logged out", async () => {
    const fetcher = stubSessions({ ends: () => Response.json({ error: "sessions" }, { status: 500 }) });
    const history = renderSecurity();
    fireEvent.click(within(await sessionRow("Phone")).getByRole("button", { name: "Log out" }));
    expect((await screen.findByRole("alert")).textContent).toBe("Could not log out that session. Try again.");
    expect(screen.getByRole("heading", { level: 2, name: "Where you're logged in" })).toBeTruthy();
    expect(screen.getByRole("list", { name: "Sessions" })).toBeTruthy();
    expect(history.location.pathname).toBe("/security");
    expect(deletes(fetcher)).toEqual(["/api/sessions/s-phone"]);
  });

  it.each([
    ["the current session ends", "This session", () => new Response(null, { status: 204 })],
    ["the brain answers 401", "Phone", () => Response.json({ error: "unauthorized" }, { status: 401 })],
  ] as const)("UPM-535 goes to /login when %s", async (_name, row, answer) => {
    stubSessions({ ends: answer });
    const history = renderSecurity();
    fireEvent.click(within(await sessionRow(row)).getByRole("button", { name: "Log out" }));
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(history.location.pathname).toBe("/login");
  });

  it("UPM-535 Log out everywhere asks first, then ends every session and goes to /login", async () => {
    const fetcher = stubSessions({});
    const history = renderSecurity();
    await screen.findByRole("list", { name: "Sessions" });
    fireEvent.click(screen.getByRole("button", { name: "Log out everywhere" }));
    const dialog = await screen.findByRole("dialog", { name: "Log out everywhere?" });
    expect(deletes(fetcher)).toEqual([]);
    fireEvent.click(within(dialog).getByRole("button", { name: "Log out everywhere" }));
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(history.location.pathname).toBe("/login");
    expect(deletes(fetcher)).toEqual(["/api/sessions"]);
  });

  it("UPM-535 Log out everywhere shows an error when the brain refuses", async () => {
    stubSessions({ all: () => Response.json({ error: "session" }, { status: 500 }) });
    const history = renderSecurity();
    await screen.findByRole("list", { name: "Sessions" });
    fireEvent.click(screen.getByRole("button", { name: "Log out everywhere" }));
    const dialog = await screen.findByRole("dialog", { name: "Log out everywhere?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Log out everywhere" }));
    expect((await screen.findByRole("alert")).textContent).toBe("Could not log out everywhere. Try again.");
    expect(screen.getByRole("list", { name: "Sessions" })).toBeTruthy();
    expect(history.location.pathname).toBe("/security");
  });
});

describe("UPM-532 security on the brain, when the step-up is canceled", () => {
  type Answer = (init?: RequestInit) => Response | Promise<Response>;

  /**
   * ada on a stale session. With `passkey` she holds Desk key and the step-up
   * prompts for it; without, she has only a password and the server names it.
   */
  function stubStale(answers: { passkey: boolean; putPassword?: Answer; get?: () => Promise<unknown>; create?: () => Promise<unknown> }) {
    vi.stubGlobal("PublicKeyCredential", {
      parseRequestOptionsFromJSON: (value: unknown) => value,
      parseCreationOptionsFromJSON: (value: unknown) => value,
    });
    const { platform, userAgent } = navigator;
    const refuse = async () => Promise.reject(new DOMException("dismissed", "NotAllowedError"));
    vi.stubGlobal("navigator", { platform, userAgent, credentials: { get: answers.get ?? refuse, create: answers.create ?? refuse } });
    const calls: { method: string; path: string; body: unknown }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const path = String(input);
        const method = init?.method ?? "GET";
        if (method !== "GET") calls.push({ method, path, body: typeof init?.body === "string" ? JSON.parse(init.body) : null });
        if (path === "/api/passkeys" && method === "GET") {
          return Response.json(answers.passkey ? [{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }] : []);
        }
        if (path === "/api/sessions") return Response.json([]);
        if (path === "/api/session") return Response.json({ user_id: "ada", has_password: true, sign_in_method: "password" });
        if (path === "/api/passkeys/step-up/options") {
          return answers.passkey ? Response.json({ publicKey: {} }) : Response.json({ error: "use password" }, { status: 409 });
        }
        if (path === "/api/session/verify/password") return new Response(null, { status: 204 });
        if (path === "/api/password" && method === "PUT" && answers.putPassword) return answers.putPassword(init);
        if (path === "/api/passkeys/options" && answers.create) return Response.json({ publicKey: {} });
        if (path === "/api/password" || path === "/api/passkeys/pk-1" || path === "/api/passkeys/options") {
          return Response.json({ error: "sign in again" }, { status: 403 });
        }
        return shellRead(path) ?? new Response(null, { status: 404 });
      }),
    );
    return calls;
  }

  async function changePassword() {
    fireEvent.click(await screen.findByRole("button", { name: "Change password" }));
    const change = await screen.findByRole("dialog", { name: "Replace your current password?" });
    fireEvent.change(within(change).getByLabelText("New password"), { target: { value: "a much longer password" } });
    fireEvent.click(within(change).getByRole("button", { name: "Change password" }));
    return { change, password: await screen.findByRole("dialog", { name: "Confirm your password" }) };
  }

  // The Passkeys section: the shell may show its own passkey offer and status lines.
  const passkeySection = () => screen.getByRole("list", { name: "Passkeys" }).parentElement!;
  const addPasskeyButton = () => within(passkeySection()).getByRole("button", { name: "Add passkey" });
  const notice = async () => (await within(passkeySection()).findByRole("status")).textContent;

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-532 8.e a canceled password dialog keeps the change dialog and its draft", async () => {
    const calls = stubStale({ passkey: false });
    renderLive();
    const { password } = await changePassword();
    fireEvent.click(within(password).getByRole("button", { name: "Cancel" }));

    expect(await notice()).toBe("Nothing was changed.");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm your password" })).toBeNull());
    const change = screen.getByRole("dialog", { name: "Replace your current password?" });
    expect((within(change).getByLabelText("New password") as HTMLInputElement).value).toBe("a much longer password");
    expect(screen.queryByRole("dialog", { name: "Confirm it is you" })).toBeNull();
    expect(calls.filter((call) => call.path === "/api/password")).toHaveLength(1);
  });

  it("UPM-532 8.e a confirmed password sends the change again once and closes the dialogs", async () => {
    let puts = 0;
    const calls = stubStale({
      passkey: false,
      putPassword: () => (puts++ === 0 ? Response.json({ error: "sign in again" }, { status: 403 }) : new Response(null, { status: 204 })),
    });
    renderLive();
    const { password } = await changePassword();
    fireEvent.change(within(password).getByLabelText("Password"), { target: { value: "correct horse" } });
    fireEvent.click(within(password).getByRole("button", { name: "Confirm password" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await toastSays("Password saved.");
    expect(calls.filter((call) => call.path === "/api/password")).toEqual([
      { method: "PUT", path: "/api/password", body: { password: "a much longer password" } },
      { method: "PUT", path: "/api/password", body: { password: "a much longer password" } },
    ]);
    expect(calls.filter((call) => call.path === "/api/session/verify/password")).toHaveLength(1);
  });

  it("UPM-532 8.f a canceled passkey prompt keeps the remove dialog open and the shell says nothing changed", async () => {
    const calls = stubStale({ passkey: true });
    renderLive();
    const item = (await screen.findByText("Desk key")).closest("li")!;
    fireEvent.click(within(item).getByRole("button", { name: "Remove" }));
    const dialog = await screen.findByRole("dialog", { name: "Remove the Desk key passkey?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove passkey" }));

    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("Nothing was changed."));
    expect(screen.getByRole("dialog", { name: "Remove the Desk key passkey?" })).toBeTruthy();
    expect(calls.filter((call) => call.path === "/api/passkeys/pk-1")).toHaveLength(1);
  });

  it("UPM-532 8.f a canceled step-up before adding a passkey says nothing changed", async () => {
    stubStale({ passkey: true });
    renderLive();
    await screen.findByText("Desk key");
    fireEvent.click(addPasskeyButton());
    expect(await notice()).toBe("Nothing was changed.");
  });

  it("UPM-532 8.f a canceled creation prompt still says the passkey prompt was canceled", async () => {
    stubStale({ passkey: true, create: async () => Promise.reject(new DOMException("dismissed", "NotAllowedError")) });
    renderLive();
    await screen.findByText("Desk key");
    fireEvent.click(addPasskeyButton());
    expect(await notice()).toBe("The passkey prompt was canceled. Try again.");
  });
});

describe("UPM-600 security messages on the brain", () => {
  /** ada with Desk key and a password on a fresh session; `change` answers PATCH and DELETE /api/passkeys/pk-1. */
  function stubPasskeys(change: () => Response) {
    vi.stubGlobal("PublicKeyCredential", {
      parseRequestOptionsFromJSON: (value: unknown) => value,
      parseCreationOptionsFromJSON: (value: unknown) => value,
    });
    const { platform, userAgent } = navigator;
    const create = vi.fn<() => Promise<unknown>>(async () => ({ toJSON: () => ({ id: "cred-2" }) }));
    vi.stubGlobal("navigator", { platform, userAgent, credentials: { get: create, create } });
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const path = String(input);
        const method = init?.method ?? "GET";
        if (path === "/api/passkeys" && method === "GET") {
          return Response.json([{ id: "pk-1", name: "Desk key", added: "2026-12-01T10:00:00Z", last_used: null }]);
        }
        if (path === "/api/sessions") return Response.json([]);
        if (path === "/api/session") {
          return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey", passkey_count: 1 });
        }
        if (path === "/api/passkeys/options") return Response.json({ publicKey: {} });
        if (path === "/api/passkeys/finish") return new Response(null, { status: 204 });
        if (path === "/api/passkeys/pk-1") return change();
        return shellRead(path) ?? new Response(null, { status: 404 });
      }),
    );
  }

  async function renameDeskKey() {
    const item = (await screen.findByText("Desk key")).closest("li")!;
    fireEvent.click(within(item).getByRole("button", { name: "Edit" }));
    fireEvent.change(screen.getByLabelText("New name for Desk key"), { target: { value: "Desk" } });
    fireEvent.click(screen.getByRole("button", { name: "Save name" }));
  }

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-600 says when a live passkey is added or renamed", async () => {
    stubPasskeys(() => new Response(null, { status: 204 }));
    renderLive();
    expect(await screen.findByText("Desk key")).toBeTruthy();
    const section = screen.getByRole("list", { name: "Passkeys" }).parentElement!;
    fireEvent.click(within(section).getByRole("button", { name: "Add passkey" }));
    await toastSays("Passkey added.");

    await renameDeskKey();
    await toastSays("Passkey renamed.");
  });

  it("UPM-600 words a failed passkey rename or remove", async () => {
    stubPasskeys(() => Response.json({ error: "conflict" }, { status: 409 }));
    renderLive();
    await renameDeskKey();
    await toastSays("Could not rename the passkey. Try again.");

    const item = screen.getByRole("list", { name: "Passkeys" }).querySelector("li")!;
    fireEvent.click(within(item).getByRole("button", { name: "Cancel" }));
    const row = (await screen.findByText("Desk key")).closest("li")!;
    fireEvent.click(within(row).getByRole("button", { name: "Remove" }));
    const dialog = await screen.findByRole("dialog", { name: "Remove the Desk key passkey?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove passkey" }));
    await toastSays("Could not remove the passkey. Try again.");
    expect(toaster().textContent).not.toContain("passkey 409");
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
