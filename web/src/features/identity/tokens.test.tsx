import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { failThenRecover, failingRead } from "../../test/failing-read";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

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

describe("API tokens", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("shows the secret only while the create dialog is open", async () => {
    renderAt("/tokens");
    expect(await screen.findByRole("heading", { level: 1, name: "API tokens" })).toBeTruthy();
    expect(await screen.findByRole("button", { name: "Create token" })).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Create token" }).click();
    });
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Ship token" } });
    act(() => {
      within(dialog).getByRole("checkbox", { name: "Task view" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Create token" }).click();
    });

    const secretNode = await within(dialog).findByTestId("token-secret");
    const secret = secretNode.textContent ?? "";
    expect(secret.startsWith("upmo_pat_")).toBe(true);
    expect(within(dialog).getByText("You will not see this token again")).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Copy" })).toBeTruthy();
    expect(toaster().textContent).not.toContain("Token created.");
    expect(toaster().textContent).not.toContain(secret);

    act(() => {
      within(dialog).getByRole("button", { name: "Close" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog")).toBeNull();
    });
    expect(document.body.textContent?.includes(secret)).toBe(false);
    expect(JSON.stringify(localStorage).includes(secret)).toBe(false);
    const hint = screen.getByTestId("token-hint").textContent ?? "";
    expect(hint.startsWith("upmo_pat_")).toBe(true);
    expect(secret.startsWith(hint)).toBe(true);
    expect(hint).not.toBe(secret);
    expect(screen.getByText("Ship token")).toBeTruthy();
    expect(screen.getByText("task:view")).toBeTruthy();

    act(() => {
      screen.getByRole("button", { name: "Revoke Ship token" }).click();
    });
    const revoke = await screen.findByRole("dialog");
    expect(within(revoke).getByText("Revoke the Ship token?")).toBeTruthy();
    act(() => {
      within(revoke).getByRole("button", { name: "Revoke token" }).click();
    });
    await toastSays("Token revoked.");
    expect(toaster().textContent).not.toContain(secret);
  });

  it("keeps the secret out of the list returned by the stub", async () => {
    const api = createStubApi();
    const created = await api.tokens.create({
      name: "Ship",
      scopes: ["task:view"],
      days: 30,
    });
    expect(created.secret.startsWith("upmo_pat_")).toBe(true);
    expect(JSON.stringify(created.token).includes(created.secret)).toBe(false);
    const listed = await api.tokens.list();
    expect(JSON.stringify(listed).includes(created.secret)).toBe(false);
    expect(listed[0]?.hint.startsWith("upmo_pat_")).toBe(true);
    created.token.name = "Mutated";
    expect((await api.tokens.list())[0]?.name).toBe("Ship");

    await api.me.viewAs("viewer");
    await expect(
      api.tokens.create({ name: "Nope", scopes: ["task:edit"], days: 90 }),
    ).rejects.toThrow("That scope is not allowed.");
    const viewOnly = await api.tokens.create({
      name: "Read",
      scopes: ["folder:view"],
      days: 365,
    });
    expect(viewOnly.secret.startsWith("upmo_pat_")).toBe(true);
    await expect(
      api.tokens.create({ name: "Empty", scopes: [], days: 30 }),
    ).rejects.toThrow("Choose at least one scope.");
  });
});

describe("live tokens", () => {
  const original = globalThis.fetch;

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    globalThis.fetch = original;
    cleanup();
  });

  it("lists a token and creates one inside the role", async () => {
    let posted = "";
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/tokens") && method === "POST") {
        posted = String(init?.body ?? "");
        return Response.json({ id: "tok", secret: "upmo_pat_secret" }, { status: 201 });
      }
      if (url.endsWith("/api/tokens/tok-1") && method === "DELETE") return new Response(null, { status: 204 });
      if (url.endsWith("/api/tokens")) {
        return Response.json([
          {
            id: "tok-1",
            name: "Ship",
            scope: ["task:view"],
            created_at: "2026-10-01T00:00:00Z",
            expires_at: "2026-12-30T00:00:00Z",
            last_used_at: null,
          },
        ]);
      }
      if (url.endsWith("/api/session")) return Response.json({ user_id: "ada" });
      if (url.endsWith("/api/members")) {
        return Response.json([{ id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } }]);
      }
      if (url.endsWith("/api/roles")) {
        return Response.json([
          { id: "role-owner", permissions: ["task:view", "task:delete", "members:manage"] },
        ]);
      }
      return shellRead(String(input)) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;

    renderAt("/tokens", createBrainApi());
    expect(await screen.findByText("Ship")).toBeTruthy();
    expect(screen.getByText("task:view")).toBeTruthy();
    expect(screen.queryByTestId("token-hint")).toBeNull();
    act(() => {
      screen.getByRole("button", { name: "Create token" }).click();
    });
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("group", { name: "Task" })).toBeTruthy();
    expect(within(dialog).getByRole("checkbox", { name: "Task view" })).toBeTruthy();
    expect(within(dialog).queryByRole("checkbox", { name: "Task delete" })).toBeNull();
    expect(within(dialog).queryByRole("group", { name: "Chat" })).toBeNull();
    expect(within(dialog).getByText(Intl.DateTimeFormat().resolvedOptions().timeZone)).toBeTruthy();
    fireEvent.change(within(dialog).getByLabelText("Expiry"), { target: { value: "15 Jan 2027" } });
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Nightly" } });
    act(() => {
      within(dialog).getByRole("checkbox", { name: "Task view" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Create token" }).click();
    });
    expect(await within(dialog).findByTestId("token-secret")).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Copy" })).toBeTruthy();
    expect(posted).toContain("Nightly");
    expect(posted).toContain("2027-01-15");
    expect(posted).toContain("task:view");
    expect(posted).not.toContain("task:delete");
    expect(toaster().textContent).not.toContain("Token created.");
    expect(toaster().textContent).not.toContain("upmo_pat_secret");

    act(() => {
      within(dialog).getByRole("button", { name: "Close" }).click();
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    act(() => {
      screen.getByRole("button", { name: "Revoke Ship" }).click();
    });
    const revoke = await screen.findByRole("dialog", { name: "Revoke the Ship?" });
    act(() => {
      within(revoke).getByRole("button", { name: "Revoke token" }).click();
    });
    await toastSays("Token revoked.");
  });

  it("offers artifact scopes and excludes delete and manage", async () => {
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/api/tokens")) return Response.json([]);
      if (url.endsWith("/api/session")) return Response.json({ user_id: "ada" });
      if (url.endsWith("/api/members")) {
        return Response.json([{ id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } }]);
      }
      if (url.endsWith("/api/roles")) {
        return Response.json([
          {
            id: "role-owner",
            permissions: ["artifact:view", "artifact:edit", "artifact:delete", "task:view", "task:delete", "members:manage"],
          },
        ]);
      }
      return shellRead(String(input)) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;

    renderAt("/tokens", createBrainApi());
    expect(await screen.findByText("No API tokens yet.")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Create token" }).click();
    });
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByRole("checkbox", { name: "Task view" });
    expect(within(dialog).getByRole("group", { name: "Artifact" })).toBeTruthy();
    expect(within(dialog).getByRole("checkbox", { name: "Artifact view" })).toBeTruthy();
    expect(within(dialog).getByRole("checkbox", { name: "Artifact edit" })).toBeTruthy();
    expect(within(dialog).queryByRole("checkbox", { name: "Artifact delete" })).toBeNull();
    expect(within(dialog).queryByRole("checkbox", { name: "Task delete" })).toBeNull();
    expect(within(dialog).queryByText("members:manage")).toBeNull();
  });

  it("UPM-532 8.g says nothing was changed when the step-up before a create is canceled", async () => {
    let posts = 0;
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (url === "/api/tokens" && method === "POST") {
        posts += 1;
        return Response.json({ error: "sign in again" }, { status: 403 });
      }
      if (url === "/api/passkeys/step-up/options") return Response.json({ error: "use password" }, { status: 409 });
      if (url === "/api/tokens") return Response.json([]);
      if (url === "/api/session") return Response.json({ user_id: "ada" });
      if (url === "/api/roles") return Response.json([{ id: "role-owner", permissions: ["task:view"] }]);
      return shellRead(url) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;

    renderAt("/tokens", createBrainApi());
    expect(await screen.findByText("No API tokens yet.")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "Create token" }).click();
    });
    const dialog = await screen.findByRole("dialog", { name: "Create token" });
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Nightly" } });
    act(() => {
      within(dialog).getByRole("checkbox", { name: "Task view" }).click();
    });
    act(() => {
      within(dialog).getByRole("button", { name: "Create token" }).click();
    });
    const password = await screen.findByRole("dialog", { name: "Confirm your password" });
    fireEvent.click(within(password).getByRole("button", { name: "Cancel" }));

    expect(await within(dialog).findByText("Nothing was changed.")).toBeTruthy();
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(within(toaster()).queryByRole("alert", { hidden: true })).toBeNull();
    expect(within(dialog).queryByTestId("token-secret")).toBeNull();
    expect((within(dialog).getByLabelText("Name") as HTMLInputElement).value).toBe("Nightly");
    expect(posts).toBe(1);
  });

  it("UPM-498 shows the error and Try again when the brain cannot list tokens, never a sample token", async () => {
    let reads = 0;
    let failing = true;
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/api/tokens") && (init?.method ?? "GET") === "GET") {
        reads += 1;
        if (failing) return Response.json({ error: "internal" }, { status: 500 });
        return Response.json([
          {
            id: "tok-1",
            name: "Ship",
            scope: ["task:view"],
            created_at: "2026-10-01T00:00:00Z",
            expires_at: "2026-12-30T00:00:00Z",
            last_used_at: null,
          },
        ]);
      }
      if (url.endsWith("/api/session")) return Response.json({ user_id: "ada" });
      if (url.endsWith("/api/members")) return Response.json([{ id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } }]);
      if (url.endsWith("/api/roles")) return Response.json([{ id: "role-owner", permissions: ["task:view"] }]);
      return shellRead(String(input)) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;

    renderAt("/tokens", createBrainApi());
    expect(await screen.findByText("Failed to load tokens.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(screen.queryByRole("list", { name: "API tokens" })).toBeNull();
    expect(screen.queryByText("No API tokens yet.")).toBeNull();
    expect(screen.queryByTestId("token-hint")).toBeNull();
    expect(document.body.textContent).not.toContain("upmo_pat_");
    // The first read and two retries on a 500.
    expect(reads).toBe(3);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Ship")).toBeTruthy();
    expect(screen.queryByText("Failed to load tokens.")).toBeNull();
    expect(reads).toBe(4);
  });

  it("UPM-593 keeps the tokens error while Try again reads", async () => {
    const read = failingRead();
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/api/tokens")) return read.answer();
      if (url.endsWith("/api/session")) return Response.json({ user_id: "ada" });
      if (url.endsWith("/api/roles")) return Response.json([{ id: "role-owner", permissions: ["task:view"] }]);
      return shellRead(url) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;
    const ship = () =>
      Response.json([
        {
          id: "tok-1",
          name: "Ship",
          scope: ["task:view"],
          created_at: "2026-10-01T00:00:00Z",
          expires_at: "2026-12-30T00:00:00Z",
          last_used_at: null,
        },
      ]);

    renderAt("/tokens", createBrainApi());
    await failThenRecover("Failed to load tokens.", read, ship, () => {
      expect(screen.queryByRole("list", { name: "API tokens" })).toBeNull();
      expect(screen.queryByText("No API tokens yet.")).toBeNull();
    });
    expect(await screen.findByText("Ship")).toBeTruthy();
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
