import { createMemoryHistory } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { failThenRecover, failingRead } from "../../test/failing-read";
import { AppProviders } from "../../theme";

function renderAt(path: string) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
    </AppProviders>,
  );
}

// Only owner and admin open Admin Settings, so the actor cy is an Admin; the
// permissions the brain lists for that role decide the controls.
type Role = { id: string; name: string; system: string; permissions: string[]; members: number };

const roles = (adminPermissions: string[], extra: Role[]) => [
  { id: "role-admin", name: "Admin", system: "admin", permissions: adminPermissions, members: 1 },
  { id: "role-people", name: "People lead", system: "", permissions: ["roles:manage", "task:view"], members: 0 },
  { id: "role-member", name: "Member", system: "member", permissions: ["task:view", "task:create"], members: 1 },
  ...extra,
];

type Write = { method: string; path: string; body: unknown };

// The live roles are answered last, after the session and the members, so the
// live role names only reach the table once the actor's own role is resolvable.
function live(adminPermissions: string[], extra: Role[] = []) {
  const writes: Write[] = [];
  let release: () => void = () => {};
  const actorServed = new Promise<void>((resolve) => {
    release = resolve;
  });
  const served = new Set<string>();
  const fetcher = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const path = url.slice(url.indexOf("/api/"));
    const method = init?.method ?? "GET";
    if (method !== "GET") {
      writes.push({ method, path, body: init?.body ? JSON.parse(String(init.body)) : null });
      return new Response(null, { status: 204 });
    }
    served.add(path);
    if (served.has("/api/session") && served.has("/api/members")) release();
    if (path === "/api/roles") {
      await actorServed;
      return Response.json(roles(adminPermissions, extra));
    }
    if (path === "/api/session") return Response.json({ user_id: "cy", has_password: true, sign_in_method: "passkey" });
    if (path === "/api/passkeys") return Response.json([{ id: "passkey" }]);
    if (path === "/api/members") {
      return Response.json([
        {
          id: "cy",
          name: "Cy",
          email: "cy@example.com",
          invited: false,
          teams: [],
          role: { id: "role-admin", name: "Admin", system: "admin" },
        },
        {
          id: "bob",
          name: "Bob",
          email: "bob@example.com",
          invited: false,
          teams: [],
          role: { id: "role-member", name: "Member", system: "member" },
        },
      ]);
    }
    return shellRead(String(input)) ?? new Response("missing", { status: 404 });
  }) as typeof fetch;
  return { fetcher, writes };
}

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(toaster().textContent).toContain(text));
}

async function settled() {
  const table = await screen.findByRole("table", { name: "Roles" });
  await within(table).findByText("People lead");
}

describe("roles page", () => {
  const original = globalThis.fetch;

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    globalThis.fetch = original;
    cleanup();
  });

  it("offers role management to a person whose own role holds roles:manage", async () => {
    const { fetcher } = live(["roles:manage", "task:view"]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");
    await settled();

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "New role" })).toBeTruthy();
      expect(screen.getByRole("button", { name: "Duplicate People lead" })).toBeTruthy();
    });
  });

  it("locks the permissions the person's own role does not hold", async () => {
    const { fetcher } = live(["roles:manage", "task:view"]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");
    await settled();

    fireEvent.click(await screen.findByRole("button", { name: "New role" }));

    await screen.findByLabelText("task:view");
    await waitFor(() => {
      expect((screen.getByLabelText("task:view") as HTMLInputElement).disabled).toBe(false);
      expect((screen.getByLabelText("task:create") as HTMLInputElement).disabled).toBe(true);
      expect((screen.getByLabelText("members:manage") as HTMLInputElement).disabled).toBe(true);
    });
  });

  it("sends a person whose own role lacks roles:manage from the Roles page to Home with a notice", async () => {
    const { fetcher } = live(["task:view"]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");

    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.getByText("You do not have permission to view that page.")).toBeTruthy();
    expect(screen.queryByRole("table", { name: "Roles" })).toBeNull();
    expect(screen.queryByRole("button", { name: "New role" })).toBeNull();
  });

  it("confirms before deleting a custom role", async () => {
    const recruiter = { id: "role-recruiter", name: "Recruiter", system: "", permissions: ["task:view"], members: 0 };
    const { fetcher, writes } = live(["roles:manage", "task:view"], [recruiter]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");
    await settled();

    const row = within(screen.getByRole("table", { name: "Roles" })).getByText("Recruiter").closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: "Delete" }));
    const dialog = await screen.findByRole("dialog", { name: "Delete Recruiter?" });
    expect(within(dialog).getByRole("button", { name: "Delete role" })).toBeTruthy();
    expect(writes).toEqual([]);

    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Delete Recruiter?" })).toBeNull();
    });
    expect(writes).toEqual([]);

    fireEvent.click(within(row).getByRole("button", { name: "Delete" }));
    const again = await screen.findByRole("dialog", { name: "Delete Recruiter?" });
    fireEvent.click(within(again).getByRole("button", { name: "Delete role" }));
    await waitFor(() => {
      expect(writes).toEqual([{ method: "DELETE", path: "/api/roles/role-recruiter", body: null }]);
    });
    await toastSays("Role deleted.");
  });

  it("UPM-600 says when a role is duplicated", async () => {
    const { fetcher, writes } = live(["roles:manage", "task:view"]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");
    await settled();

    fireEvent.click(await screen.findByRole("button", { name: "Duplicate People lead" }));
    await toastSays("Role duplicated.");
    expect(writes).toEqual([{ method: "POST", path: "/api/roles/role-people/duplicate", body: { name: "People lead copy" } }]);
  });

  it("shows the full grantable permission catalog", async () => {
    const { fetcher } = live(["roles:manage", "task:view"]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");
    await settled();

    fireEvent.click(await screen.findByRole("button", { name: "New role" }));
    const dialog = await screen.findByRole("dialog", { name: "New role" });
    expect(within(dialog).getAllByRole("checkbox")).toHaveLength(37);
    for (const name of [
      "artifact:create",
      "artifact:view",
      "artifact:edit",
      "artifact:share",
      "artifact:delete",
      "audit:view",
      "usage:view",
    ]) {
      expect(within(dialog).getByLabelText(name)).toBeTruthy();
    }
    expect(within(dialog).queryByLabelText("owners:manage")).toBeNull();
  });

  it("displays all existing permissions on a duplicated role", async () => {
    const copy = {
      id: "role-copy",
      name: "People lead copy",
      system: "",
      permissions: ["audit:view", "usage:view", "artifact:edit", "custom:legacy"],
      members: 0,
    };
    const { fetcher, writes } = live(["roles:manage", "audit:view", "usage:view", "artifact:edit"], [copy]);
    globalThis.fetch = fetcher;
    renderAt("/admin/roles");
    await settled();

    const row = within(screen.getByRole("table", { name: "Roles" })).getByText("People lead copy").closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: "Edit" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit role" });
    for (const name of ["audit:view", "usage:view", "artifact:edit", "custom:legacy"]) {
      expect((within(dialog).getByLabelText(name) as HTMLInputElement).checked).toBe(true);
    }
    expect((within(dialog).getByLabelText("custom:legacy") as HTMLInputElement).disabled).toBe(true);
    expect((within(dialog).getByLabelText("audit:view") as HTMLInputElement).disabled).toBe(false);

    fireEvent.click(within(dialog).getByRole("button", { name: "Save role" }));
    await waitFor(() => {
      expect(writes).toEqual([
        {
          method: "PUT",
          path: "/api/roles/role-copy",
          body: { name: "People lead copy", permissions: ["audit:view", "usage:view", "artifact:edit"] },
        },
      ]);
    });
    await toastSays("Role saved.");
  });

  it("drops Members from Management right after the actor removes members:manage from their own role", async () => {
    let leadPermissions = ["members:manage", "roles:manage", "task:view"];
    const { fetcher } = live([]);
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (method === "PUT" && path.endsWith("/api/roles/role-lead")) {
        leadPermissions = (JSON.parse(String(init?.body)) as { permissions: string[] }).permissions;
        return new Response(null, { status: 204 });
      }
      if (path.endsWith("/api/roles")) {
        return Response.json([{ id: "role-lead", name: "Lead", system: "", permissions: leadPermissions, members: 1 }]);
      }
      if (path.endsWith("/api/members")) {
        return Response.json([
          { id: "cy", name: "Cy", email: "cy@example.com", invited: false, teams: [], role: { id: "role-lead", name: "Lead", system: "" } },
        ]);
      }
      return fetcher(input, init);
    }) as typeof fetch;
    renderAt("/admin/roles");
    const nav = await screen.findByRole("navigation", { name: "Main" });
    await within(nav).findByRole("link", { name: "Members" });

    const row = (await within(screen.getByRole("table", { name: "Roles" })).findByText("Lead")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: "Edit" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit role" });
    fireEvent.click(within(dialog).getByLabelText("members:manage"));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save role" }));

    await waitFor(() => {
      expect(leadPermissions).toEqual(["roles:manage", "task:view"]);
    });
    await waitFor(() => {
      expect(within(nav).queryByRole("link", { name: "Members" })).toBeNull();
    });
    expect(within(nav).getByRole("link", { name: "Roles" })).toBeTruthy();
  });

  it("UPM-532 8.d keeps the role dialog open as typed when the password step-up is canceled", async () => {
    const { fetcher, writes } = live(["roles:manage", "task:view"]);
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (method === "PUT" && path === "/api/roles/role-people") {
        writes.push({ method, path, body: JSON.parse(String(init?.body)) });
        return Response.json({ error: "sign in again" }, { status: 403 });
      }
      if (path === "/api/passkeys/step-up/options") return Response.json({ error: "use password" }, { status: 409 });
      return fetcher(input, init);
    }) as typeof fetch;
    renderAt("/admin/roles");
    await settled();

    const row = within(screen.getByRole("table", { name: "Roles" })).getByText("People lead").closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: "Edit" }));
    const editing = await screen.findByRole("dialog", { name: "Edit role" });
    fireEvent.change(within(editing).getByLabelText("Role name"), { target: { value: "Finance leads" } });
    fireEvent.click(within(editing).getByRole("button", { name: "Save role" }));
    const password = await screen.findByRole("dialog", { name: "Confirm your password" });
    fireEvent.click(within(password).getByRole("button", { name: "Cancel" }));

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("Nothing was changed."));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm your password" })).toBeNull());
    expect(toaster().textContent).not.toContain("Role saved.");
    const still = screen.getByRole("dialog", { name: "Edit role" });
    expect((within(still).getByLabelText("Role name") as HTMLInputElement).value).toBe("Finance leads");
    expect(writes.filter((write) => write.method === "PUT")).toHaveLength(1);
  });

  it("UPM-498 shows the error and Try again when the brain cannot list roles, never the default roles", async () => {
    let reads = 0;
    let failing = true;
    const { fetcher } = live(["roles:manage", "task:view"]);
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith("/api/roles")) {
        reads += 1;
        // The /admin guard's read, shared with the shell, comes first; the page's own read is the one that fails.
        if (failing && reads > 1) return Response.json({ error: "internal" }, { status: 500 });
      }
      return fetcher(input, init);
    }) as typeof fetch;
    renderAt("/admin/roles");

    expect(await screen.findByText("Failed to load roles.", undefined, { timeout: 3000 })).toBeTruthy();
    const table = screen.getByRole("table", { name: "Roles" });
    for (const name of ["Owner", "Admin", "Member", "Viewer"]) {
      expect(within(table).queryByText(name)).toBeNull();
    }
    expect(screen.queryByRole("button", { name: "New role" })).toBeNull();
    // The guard's read, then the page's first read and two retries on a 500.
    expect(reads).toBe(4);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await settled();
    expect(screen.queryByText("Failed to load roles.")).toBeNull();
    expect(reads).toBe(5);
  });

  it("UPM-593 keeps the roles error while Try again reads", async () => {
    const read = failingRead();
    const { fetcher } = live(["roles:manage", "task:view"]);
    let guarded = false;
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith("/api/roles")) {
        if (guarded) return read.answer();
        // The /admin guard's read, shared with the shell, comes first and succeeds.
        guarded = true;
      }
      return fetcher(input, init);
    }) as typeof fetch;
    renderAt("/admin/roles");

    const good = () => Response.json(roles(["roles:manage", "task:view"], []));
    await failThenRecover("Failed to load roles.", read, good, () => {
      const table = screen.getByRole("table", { name: "Roles" });
      for (const name of ["Owner", "Admin", "Member", "Viewer"]) {
        expect(within(table).queryByText(name)).toBeNull();
      }
      expect(screen.queryByRole("button", { name: "New role" })).toBeNull();
    });
    expect(within(screen.getByRole("table", { name: "Roles" })).getByText("Admin")).toBeTruthy();
    expect(await screen.findByRole("button", { name: "New role" })).toBeTruthy();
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
