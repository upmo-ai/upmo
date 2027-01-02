import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { BrainError, passkeyOfferStorageKey, type ApiClient } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

const offerName = "Add a passkey for next time";

function renderHome(client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: ["/"] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(toaster().textContent).toContain(text));
}

// The brain's /api/session answer. passkey_count is left out when the brain
// does not send it.
function stubSession(body: { sign_in_method?: string; passkey_count?: number }) {
  vi.stubGlobal(
    "fetch",
    vi.fn<(input: RequestInfo | URL) => Promise<Response>>(async (input) => {
      if (String(input).includes("/api/session")) {
        return new Response(JSON.stringify({ user_id: "sam", has_password: true, ...body }), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      return new Response("{}", { status: 200 });
    }),
  );
}

// Waits for Home, then gives the offer a moment to appear. True when it did.
async function offerAppears() {
  expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  try {
    await screen.findByRole("region", { name: offerName }, { timeout: 300 });
    return true;
  } catch {
    return false;
  }
}

describe("passkey offer", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("passkey offer: a one-time link sign-in shows no offer", async () => {
    stubSession({ sign_in_method: "link", passkey_count: 0 });
    renderHome();
    expect(await offerAppears()).toBe(false);
  });

  it("passkey offer: a one-time link sign-in shows no offer when the session sends no passkey count", async () => {
    stubSession({ sign_in_method: "link" });
    renderHome();
    expect(await offerAppears()).toBe(false);
  });

  it("passkey offer: a password sign-in without a passkey shows the offer", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    renderHome();
    expect(await screen.findByRole("region", { name: offerName })).toBeTruthy();
  });

  it("passkey offer: a password sign-in with a passkey shows no offer", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 1 });
    renderHome();
    expect(await offerAppears()).toBe(false);
  });

  it("passkey offer: a passkey sign-in shows no offer", async () => {
    stubSession({ sign_in_method: "passkey", passkey_count: 0 });
    renderHome();
    expect(await offerAppears()).toBe(false);
  });

  it("passkey offer: Not now hides it and it stays hidden after the api is created again", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    renderHome();
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });
    expect(localStorage.getItem(passkeyOfferStorageKey("sam"))).not.toBeNull();
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(toaster().children).toHaveLength(0);

    cleanup();
    renderHome();
    expect(await offerAppears()).toBe(false);
  });

  it("passkey offer: a successful Add passkey stays dismissed after the api is created again", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    renderHome();
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Add passkey" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });
    await toastSays("Passkey added.");

    cleanup();
    renderHome();
    expect(await offerAppears()).toBe(false);
  });

  it("passkey offer: the dismissal is kept per member", async () => {
    const first = createStubApi();
    await first.me.dismissPasskeyOffer();
    expect((await first.me.current()).offerDismissed).toBe(true);

    const again = createStubApi();
    expect((await again.me.current()).offerDismissed).toBe(true);
    expect((await again.me.viewAs("member")).offerDismissed).toBe(false);
    expect((await again.me.viewAs("admin")).offerDismissed).toBe(true);
  });

  it("passkey offer: a dismissal survives a reload of the session", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    const api = createStubApi();
    await api.me.dismissPasskeyOffer();
    expect((await api.session.get()).offerDismissed).toBe(true);
    expect((await api.me.current()).offerDismissed).toBe(true);
    expect(localStorage.getItem(passkeyOfferStorageKey("sam"))).not.toBeNull();
  });

  it("passkey offer: a new sign-in clears the stored dismissal for that member only", async () => {
    const api = createStubApi();
    await api.me.dismissPasskeyOffer();
    await api.me.viewAs("member");
    await api.me.dismissPasskeyOffer();
    await api.me.viewAs("admin");

    expect((await api.me.signIn("password")).offerDismissed).toBe(false);
    expect(localStorage.getItem(passkeyOfferStorageKey("sam"))).toBeNull();
    expect((await api.me.viewAs("member")).offerDismissed).toBe(true);
  });

  it("passkey offer: a new sign-in clears the in-page dismissal when storage is blocked", async () => {
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    vi.spyOn(Storage.prototype, "removeItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    const api = createStubApi();
    await api.me.dismissPasskeyOffer();
    expect((await api.me.current()).offerDismissed).toBe(true);
    expect((await api.me.signIn("password")).offerDismissed).toBe(false);
  });

  it("passkey offer: the passkey count is unknown when the session sends none, and the offer still shows", async () => {
    stubSession({ sign_in_method: "password" });
    const api = createStubApi();
    expect((await api.session.get()).passkeyCount).toBeUndefined();
    expect((await api.me.signIn("password")).passkeyCount).toBeUndefined();
    await api.passkeys.add("This device");
    expect((await api.session.get()).passkeyCount).toBeUndefined();

    cleanup();
    localStorage.clear();
    renderHome();
    expect(await screen.findByRole("region", { name: offerName })).toBeTruthy();
  });

  it("passkey offer: the passkey count is read from the session when it is sent", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 2 });
    const api = createStubApi();
    expect((await api.session.get()).passkeyCount).toBe(2);
  });

  it("passkey offer: storage that throws does not break the app", async () => {
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    renderHome();
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });
    expect(screen.getByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  });

  it("UPM-498 passkey offer: Add passkey on the brain makes a real passkey and the offer stays hidden", async () => {
    vi.stubGlobal("PublicKeyCredential", {
      parseRequestOptionsFromJSON: (value: unknown) => value,
      parseCreationOptionsFromJSON: (value: unknown) => value,
    });
    const { platform, userAgent } = navigator;
    const create = vi.fn<() => Promise<unknown>>(async () => ({ toJSON: () => ({ id: "cred-1" }) }));
    vi.stubGlobal("navigator", { platform, userAgent, credentials: { get: create, create } });
    const fetcher = vi.fn<typeof fetch>(async (input) => {
      const path = String(input);
      if (path === "/api/session") {
        return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      }
      const live = liveRead(path);
      if (live) return live;
      if (path === "/api/passkeys") return Response.json([]);
      if (path === "/api/passkeys/options") return Response.json({ publicKey: {} });
      if (path === "/api/passkeys/finish") return new Response(null, { status: 204 });
      return new Response("missing", { status: 404 });
    });
    vi.stubGlobal("fetch", fetcher);

    renderHome(createBrainApi());
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Add passkey" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });
    await toastSays("Passkey added.");
    const posts = fetcher.mock.calls
      .filter(([, init]) => init?.method === "POST")
      .map(([input]) => String(input));
    expect(posts).toEqual(["/api/passkeys/options", "/api/passkeys/finish"]);
    expect(create).toHaveBeenCalledTimes(1);

    cleanup();
    renderHome(createBrainApi());
    expect(await offerAppears()).toBe(false);
  });

  it("UPM-532 8.k passkey offer: a canceled step-up before Add passkey keeps the offer up", async () => {
    vi.stubGlobal("PublicKeyCredential", { parseCreationOptionsFromJSON: (value: unknown) => value });
    const fetcher = vi.fn<typeof fetch>(async (input) => {
      const path = String(input);
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      if (path === "/api/passkeys") return Response.json([]);
      // A stale session on an account with no passkey: the server names the password.
      if (path === "/api/passkeys/options") return Response.json({ error: "sign in again" }, { status: 403 });
      if (path === "/api/passkeys/step-up/options") return Response.json({ error: "use password" }, { status: 409 });
      return liveRead(path) ?? Response.json({ error: "not found" }, { status: 404 });
    });
    vi.stubGlobal("fetch", fetcher);
    const client = createBrainApi();
    const dismiss = vi.spyOn(client.me, "dismissPasskeyOffer");

    renderHome(client);
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Add passkey" }).click();
    });
    const dialog = await screen.findByRole("dialog", { name: "Confirm your password" });
    act(() => {
      within(dialog).getByRole("button", { name: "Cancel" }).click();
    });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm your password" })).toBeNull());
    await waitFor(() => expect(within(toaster()).getByRole("alert").textContent).toContain("Nothing was changed."));

    expect(screen.getByRole("region", { name: offerName })).toBeTruthy();
    expect(dismiss).not.toHaveBeenCalled();
    expect(fetcher.mock.calls.filter(([input]) => String(input) === "/api/passkeys/options")).toHaveLength(1);
  });

  it("UPM-600 a failed Add passkey says so and keeps the offer", async () => {
    vi.stubGlobal("PublicKeyCredential", { parseCreationOptionsFromJSON: (value: unknown) => value });
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const path = String(input);
        if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
        if (path === "/api/passkeys") return Response.json([]);
        if (path === "/api/passkeys/options") return new Response(null, { status: 500 });
        return liveRead(path) ?? Response.json({ error: "not found" }, { status: 404 });
      }),
    );
    renderHome(createBrainApi());
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Add passkey" }).click();
    });
    await waitFor(() =>
      expect(within(toaster()).getByRole("alert").textContent).toContain("Could not add the passkey. Try again."),
    );
    expect(toaster().textContent).not.toContain("passkey 500");
    expect(screen.getByRole("region", { name: offerName })).toBeTruthy();
  });

  it("UPM-600 a failed Not now says so and keeps the offer", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    const client = createStubApi();
    vi.spyOn(client.me, "dismissPasskeyOffer").mockRejectedValue(new Error("storage is full"));
    renderHome(client);
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() =>
      expect(within(toaster()).getByRole("alert").textContent).toContain("Could not hide the offer. Try again."),
    );
    expect(toaster().textContent).not.toContain("storage is full");
    expect(screen.getByRole("region", { name: offerName })).toBeTruthy();
  });

  it("UPM-600 sends an expired session to sign in", async () => {
    stubSession({ sign_in_method: "password", passkey_count: 0 });
    const client = createStubApi();
    vi.spyOn(client.passkeys, "add").mockRejectedValue(new BrainError(401, "unauthorized"));
    const history = renderHome(client);
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Add passkey" }).click();
    });
    await waitFor(() => expect(history.location.pathname).toBe("/login"));
    expect(document.querySelector(".upmo-toaster")?.textContent ?? "").toBe("");
  });

  /** A live brain for ada after a password sign-in; GET /api/passkeys gives `passkeys()`. The session sends no passkey count. */
  function brain(passkeys: () => Response | Promise<Response>) {
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const path = String(input);
        if (path === "/api/session") {
          return Response.json({ user_id: "ada", sign_in_method: "password", signed_in_at: "2026-12-20T09:00:00Z", has_password: true });
        }
        if (path === "/api/passkeys") return passkeys();
        return liveRead(path) ?? Response.json({ error: "not found" }, { status: 404 });
      }),
    );
  }

  it("UPM-499 passkey offer: a live password sign-in with a passkey in GET /api/passkeys shows no offer", async () => {
    brain(() => Response.json([{ id: "pk" }]));
    renderHome(createBrainApi());
    expect(await offerAppears()).toBe(false);
  });

  it("UPM-499 passkey offer: a failed GET /api/passkeys keeps Home and still shows the offer", async () => {
    brain(() => Response.json({ error: "unavailable" }, { status: 500 }));
    renderHome(createBrainApi());
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(await screen.findByRole("region", { name: offerName })).toBeTruthy();
    expect(screen.queryByText("Upmo can't reach the server.")).toBeNull();
  });

  it("UPM-499 passkey offer: no offer while GET /api/passkeys is pending, and none once it lists a passkey", async () => {
    let release!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      release = resolve;
    });
    brain(() => pending);
    renderHome(createBrainApi());
    expect(await offerAppears()).toBe(false);

    release(Response.json([{ id: "pk" }]));
    expect(await offerAppears()).toBe(false);
  });
});

/** The live reads every App shell makes: ada as Owner, and the workspace. Null for any other path. */
function liveRead(path: string): Response | null {
  if (path === "/api/members") {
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
  if (path === "/api/workspace") return Response.json({ name: "Northwind" });
  if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
    return Response.json([]);
  }
  return null;
}
