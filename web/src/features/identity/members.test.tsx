import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { failThenRecover, failingRead, findLoadError, holdTryAgain } from "../../test/failing-read";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import { lastOwnerReason } from "./rules";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
}

function selectInput(name: string) {
  const input = screen.getAllByLabelText(name).find((element) => element.tagName === "INPUT");
  if (!input) throw new Error(`no select named ${name}`);
  return input as HTMLInputElement;
}

function selectOptions(name: string) {
  const listbox = screen.getByRole("listbox", { name, hidden: true });
  return within(listbox)
    .getAllByRole("option", { hidden: true })
    .map((option) => option.textContent);
}

function chooseOption(name: string, option: string) {
  act(() => {
    fireEvent.click(selectInput(name));
  });
  const listbox = screen.getByRole("listbox", { name, hidden: true });
  act(() => {
    fireEvent.click(within(listbox).getByRole("option", { name: option, hidden: true }));
  });
}

function toastRoot(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(toastRoot().textContent).toContain(text));
}

function viewAs(name: "Admin" | "Member" | "Viewer") {
  act(() => {
    within(screen.getByRole("group", { name: "View as" })).getByRole("button", { name }).click();
  });
}

describe("members", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("hides invite, role, and remove controls for a member and a viewer", async () => {
    renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Members" })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Admin Settings" })).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Settings" })).toBeNull();
    expect(await screen.findByRole("button", { name: "Invite" })).toBeTruthy();
    expect(screen.getByText("ada@aster.example")).toBeTruthy();
    expect(screen.getAllByText("Finance").length).toBeGreaterThan(0);

    viewAs("Member");
    await waitFor(() => {
      expect(screen.queryByRole("button", { name: "Invite" })).toBeNull();
    });
    expect(screen.queryByLabelText(/Role for /)).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove" })).toBeNull();
    expect(screen.getByText("Ada Okonkwo")).toBeTruthy();

    viewAs("Viewer");
    await waitFor(() => {
      expect(screen.queryByRole("button", { name: "Invite" })).toBeNull();
    });
    expect(screen.queryByLabelText(/Role for /)).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove" })).toBeNull();

    viewAs("Admin");
    expect(await screen.findByRole("button", { name: "Invite" })).toBeTruthy();
  });

  it("keeps the last owner in place and does not offer Owner on invite", async () => {
    renderAt("/admin");
    await screen.findAllByLabelText("Role for Ada Okonkwo");
    expect(selectInput("Role for Ada Okonkwo").disabled).toBe(true);
    expect(screen.getByText(lastOwnerReason)).toBeTruthy();
    const adaRow = screen.getByText("Ada Okonkwo").closest("tr")!;
    const removeOwner = within(adaRow).getByRole("button", { name: "Remove" });
    expect(removeOwner.getAttribute("aria-disabled")).toBe("true");

    expect(selectOptions("Invite role")).toEqual(["Admin", "Member", "Viewer"]);
    expect(within(screen.getByRole("group", { name: "View as" })).queryByRole("button", { name: "Owner" })).toBeNull();
  });

  it("does not demote the owner or invite a second one", async () => {
    const api = createStubApi();
    await expect(api.members.setRole("ada", "member")).rejects.toThrow(lastOwnerReason);
    await expect(api.members.remove("ada")).rejects.toThrow(lastOwnerReason);
    await expect(
      api.members.invite({ email: "owner@aster.example", role: "owner" as "admin" }),
    ).rejects.toThrow("Owner is not a choosable role.");
    await api.me.viewAs("member");
    const members = await api.members.list();
    expect(members.find((member) => member.id === "ada")?.role).toBe("owner");
    expect(members.filter((member) => member.role === "owner")).toHaveLength(1);
    members[0]!.name = "Mutated";
    expect((await api.members.list())[0]?.name).toBe("Ada Okonkwo");
  });

  it("shows a message in the shell when a role change is refused and allows closing it", async () => {
    const base = createStubApi();
    const client: ApiClient = {
      ...base,
      members: {
        ...base.members,
        async setRole() {
          throw new Error("Role change refused.");
        },
      },
    };
    const history = createMemoryHistory({ initialEntries: ["/admin"] });
    render(
      <AppProviders>
        <App history={history} client={client} />
      </AppProviders>,
    );

    await screen.findAllByLabelText("Role for Lee Chen");
    chooseOption("Role for Lee Chen", "Admin");
    const dialog = await screen.findByRole("dialog", { name: "Change Lee Chen's role?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Change role" }));

    const toaster = await waitFor(() => {
      const root = document.querySelector<HTMLElement>(".upmo-toaster");
      expect(root?.textContent).toContain("Role change refused.");
      return root!;
    });
    const alert = within(toaster).getByRole("alert");
    expect(alert.textContent).toContain("Role change refused.");

    const closeBtn = within(alert).getByRole("button", { name: "Dismiss" });
    act(() => {
      closeBtn.click();
    });
    await waitFor(() => {
      expect(screen.queryByText("Role change refused.")).toBeNull();
    });
  });

  it("confirms before changing a stub member role", async () => {
    const base = createStubApi();
    const calls: [string, string][] = [];
    const client: ApiClient = {
      ...base,
      members: {
        ...base.members,
        async setRole(id, role) {
          calls.push([id, role]);
          return base.members.setRole(id, role);
        },
      },
    };
    renderAt("/admin", client);

    await screen.findAllByLabelText("Role for Lee Chen");
    chooseOption("Role for Lee Chen", "Admin");
    const dialog = await screen.findByRole("dialog", { name: "Change Lee Chen's role?" });
    expect(dialog.textContent).toContain("Member");
    expect(dialog.textContent).toContain("Admin");
    expect(calls).toEqual([]);

    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Change Lee Chen's role?" })).toBeNull();
    });
    expect(calls).toEqual([]);
    expect(selectInput("Role for Lee Chen").value).toBe("Member");

    chooseOption("Role for Lee Chen", "Admin");
    const again = await screen.findByRole("dialog", { name: "Change Lee Chen's role?" });
    fireEvent.click(within(again).getByRole("button", { name: "Change role" }));
    await waitFor(() => {
      expect(calls).toEqual([["lee", "admin"]]);
    });
    await toastSays("Role changed.");
  });

  it("UPM-600 says when a stub member is removed", async () => {
    renderAt("/admin");
    await screen.findAllByLabelText("Role for Lee Chen");
    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ned@aster.example" } });
    fireEvent.click(screen.getByRole("button", { name: "Invite" }));
    await toastSays("Member invited.");

    const leeRow = screen.getByText("Lee Chen").closest("tr")!;
    fireEvent.click(within(leeRow).getByRole("button", { name: "Remove" }));
    const dialog = await screen.findByRole("dialog", { name: "Remove Lee Chen?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove member" }));
    await toastSays("Member removed.");
    await waitFor(() => expect(screen.queryByText("Lee Chen")).toBeNull());
  });
});

describe("live members", () => {
  const original = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = original;
    cleanup();
  });

  it("invites with a copy link and offers roles the person can manage", async () => {
    let copied = "";
    Object.assign(navigator, {
      clipboard: {
        writeText: async (value: string) => {
          copied = value;
        },
      },
    });
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (url.endsWith("/api/teams")) return Response.json([{ id: "team-finance", name: "Finance" }]);
      if (url.endsWith("/api/roles")) {
        return Response.json([
          {
            id: "role-owner",
            name: "Owner",
            system: "owner",
            permissions: ["roles:manage", "members:manage", "teams:manage", "owners:manage"],
            members: 1,
          },
          { id: "role-member", name: "Member", system: "member", permissions: ["task:view"], members: 1 },
        ]);
      }
      if (url.endsWith("/api/session")) {
        return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey" });
      }
      if (url.endsWith("/api/passkeys")) return Response.json([{ id: "passkey" }]);
      if (url.endsWith("/api/members") && method === "POST") {
        return Response.json({
          id: "new",
          name: "Ned",
          email: "ned@example.com",
          invited: true,
          teams: [],
          role: { id: "role-member", name: "Member", system: "member" },
          token: "invite-token",
        });
      }
      if (url.endsWith("/api/members")) {
        return Response.json([
          {
            id: "ada",
            name: "Ada",
            email: "ada@example.com",
            invited: false,
            teams: [],
            role: { id: "role-owner", name: "Owner", system: "owner" },
          },
          {
            id: "bob",
            name: "Bob",
            email: "bob@example.com",
            invited: true,
            teams: [],
            role: { id: "role-member", name: "Member", system: "member" },
          },
        ]);
      }
      return shellRead(String(input)) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;

    renderAt("/admin", createBrainApi());
    expect(await screen.findByLabelText("Name")).toBeTruthy();
    expect(screen.queryByRole("group", { name: "View as" })).toBeNull();
    expect(screen.queryByLabelText("Role for Ada")).toBeNull();
    expect(selectInput("Role for Bob")).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Roles" })).toBeNull();
    expect(screen.queryByRole("button", { name: "New role" })).toBeNull();
    expect(screen.queryByRole("button", { name: "New team" })).toBeNull();
    expect(screen.getByLabelText("Finance for Ada")).toBeTruthy();
    expect(screen.queryByLabelText("Finance for Bob")).toBeNull();
    expect(screen.getByRole("button", { name: "New invite link" })).toBeTruthy();
    const adaRow = screen.getByText("ada@example.com").closest("tr")!;
    expect(within(adaRow).queryByRole("button", { name: "Remove" })).toBeNull();

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ned@example.com" } });
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Ned" } });
    chooseOption("Invite role", "Member");
    fireEvent.click(screen.getByRole("button", { name: "Invite" }));

    const link = await screen.findByLabelText("Invite link");
    expect((link as HTMLInputElement).value).toBe(`${window.location.origin}/login/link#invite-token`);
    await toastSays("Member invited.");
    expect(toastRoot().textContent).not.toContain("invite-token");
    fireEvent.click(screen.getByRole("button", { name: "Copy" }));
    await waitFor(() => {
      expect(copied).toBe(`${window.location.origin}/login/link#invite-token`);
    });

    cleanup();
    renderAt("/admin/teams", createBrainApi());
    expect(await screen.findByRole("button", { name: "New team" })).toBeTruthy();

    cleanup();
    renderAt("/admin/roles", createBrainApi());
    expect(await screen.findByRole("heading", { name: "Roles" })).toBeTruthy();
    // Role management waits for the session and the members: the brain names the role.
    expect(await screen.findByRole("button", { name: "New role" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Duplicate Owner" })).toBeTruthy();
    const ownerRow = screen.getByRole("button", { name: "Duplicate Owner" }).closest("tr")!;
    expect(within(ownerRow).queryByRole("button", { name: "Delete" })).toBeNull();
  });

  it("decides the member controls from the role's permissions, not its name", async () => {
    // Only owner and admin open Admin Settings, so cy holds an admin role; its permissions decide the controls.
    const live = (permissions: string[]) =>
      (async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.endsWith("/api/teams")) return Response.json([]);
        if (url.endsWith("/api/roles")) {
          return Response.json([
            { id: "role-people", name: "People lead", system: "admin", permissions, members: 1 },
            { id: "role-member", name: "Member", system: "member", permissions: ["task:view"], members: 1 },
          ]);
        }
        if (url.endsWith("/api/session")) {
          return Response.json({ user_id: "cy", has_password: true, sign_in_method: "passkey" });
        }
        if (url.endsWith("/api/passkeys")) return Response.json([{ id: "passkey" }]);
        if (url.endsWith("/api/members")) {
          return Response.json([
            {
              id: "cy",
              name: "Cy",
              email: "cy@example.com",
              invited: false,
              teams: [],
              role: { id: "role-people", name: "People lead", system: "admin" },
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

    globalThis.fetch = live(["members:manage", "task:view"]);
    renderAt("/admin", createBrainApi());
    expect(await screen.findAllByLabelText("Role for Bob")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Invite" })).toBeTruthy();
    cleanup();

    globalThis.fetch = live(["task:view"]);
    renderAt("/admin", createBrainApi());
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.getByText("You do not have permission to view that page.")).toBeTruthy();
    expect(screen.queryByLabelText("Role for Bob")).toBeNull();
    expect(screen.queryByRole("button", { name: "Invite" })).toBeNull();
  });

  it("confirms before changing a live member role", async () => {
    const { fetcher, writes } = team("cy");
    globalThis.fetch = fetcher;
    renderAt("/admin", createBrainApi());

    await screen.findAllByLabelText("Role for Bob");
    chooseOption("Role for Bob", "Admin");
    const dialog = await screen.findByRole("dialog", { name: "Change Bob's role?" });
    expect(dialog.textContent).toContain("Member");
    expect(dialog.textContent).toContain("Admin");
    expect(within(dialog).getByRole("button", { name: "Change role" })).toBeTruthy();
    expect(writes).toEqual([]);

    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Change Bob's role?" })).toBeNull();
    });
    expect(writes).toEqual([]);
    expect(selectInput("Role for Bob").value).toBe("Member");

    chooseOption("Role for Bob", "Admin");
    const again = await screen.findByRole("dialog", { name: "Change Bob's role?" });
    fireEvent.click(within(again).getByRole("button", { name: "Change role" }));
    await waitFor(() => {
      expect(writes).toEqual([{ method: "PUT", path: "/api/members/bob/role", body: { role_id: "role-admin" } }]);
    });
    await toastSays("Role changed.");
  });

  it("UPM-600 says when a member is removed", async () => {
    const { fetcher, writes } = team("cy");
    globalThis.fetch = fetcher;
    renderAt("/admin", createBrainApi());

    const bobRow = (await screen.findByText("bob@example.com")).closest("tr")!;
    fireEvent.click(within(bobRow).getByRole("button", { name: "Remove" }));
    const dialog = await screen.findByRole("dialog", { name: "Remove Bob?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove member" }));
    await toastSays("Member removed.");
    expect(writes).toEqual([{ method: "DELETE", path: "/api/members/bob", body: null }]);
  });

  it("UPM-600 says when a member joins or leaves a team", async () => {
    const { fetcher, writes } = team("cy");
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input);
      if ((init?.method ?? "GET") !== "GET") return fetcher(input, init);
      if (path === "/api/teams") return Response.json([{ id: "team-finance", name: "Finance" }]);
      if (path === "/api/members") {
        const people = (await (await fetcher(input, init)).json()) as { id: string; teams: string[] }[];
        return Response.json(people.map((person) => (person.id === "bob" ? { ...person, teams: ["Finance"] } : person)));
      }
      return fetcher(input, init);
    }) as typeof fetch;
    renderAt("/admin", createBrainApi());

    fireEvent.click(await screen.findByRole("checkbox", { name: "Finance for Alice" }));
    await toastSays("Added to the team.");
    fireEvent.click(screen.getByRole("checkbox", { name: "Finance for Bob" }));
    await toastSays("Removed from the team.");
    expect(writes).toEqual([
      { method: "POST", path: "/api/teams/team-finance/members", body: { user_id: "alice" } },
      { method: "DELETE", path: "/api/teams/team-finance/members/bob", body: null },
    ]);
  });

  it("hides Owner from non-owners in the member row select", async () => {
    globalThis.fetch = team("cy").fetcher;
    renderAt("/admin", createBrainApi());

    await screen.findAllByLabelText("Role for Bob");
    act(() => {
      fireEvent.click(selectInput("Role for Bob"));
    });
    expect(selectOptions("Role for Bob")).toEqual(["Admin", "Member"]);
    expect(screen.queryByLabelText("Role for Alice")).toBeNull();
    const aliceRow = screen.getByText("alice@example.com").closest("tr")!;
    expect(within(aliceRow).getByText("Owner")).toBeTruthy();
    cleanup();

    globalThis.fetch = team("alice").fetcher;
    renderAt("/admin", createBrainApi());
    await screen.findAllByLabelText("Role for Bob");
    act(() => {
      fireEvent.click(selectInput("Role for Bob"));
    });
    expect(selectOptions("Role for Bob")).toEqual(["Owner", "Admin", "Member"]);
  });

  it("UPM-498 shows the error and Try again when the brain cannot list members, never the sample members", async () => {
    let reads = 0;
    let failing = true;
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/api/members")) {
        reads += 1;
        // The /admin guard's read, shared with the shell, comes first; the page's own read is the one that fails.
        if (failing && reads > 1) return Response.json({ error: "internal" }, { status: 500 });
        return Response.json([
          {
            id: "ada",
            name: "Ada",
            email: "ada@example.com",
            invited: false,
            teams: [],
            role: { id: "role-owner", name: "Owner", system: "owner" },
          },
        ]);
      }
      if (url.endsWith("/api/teams")) return Response.json([]);
      if (url.endsWith("/api/roles")) {
        return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage"] }]);
      }
      if (url.endsWith("/api/session")) {
        return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey" });
      }
      if (url.endsWith("/api/passkeys")) return Response.json([{ id: "passkey" }]);
      return shellRead(String(input)) ?? new Response("missing", { status: 404 });
    }) as typeof fetch;

    renderAt("/admin", createBrainApi());
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();
    expect(screen.queryByText("Ada Okonkwo")).toBeNull();
    expect(screen.queryByText("ada@aster.example")).toBeNull();
    expect(screen.queryByRole("group", { name: "View as" })).toBeNull();
    const before = reads;

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("ada@example.com")).toBeTruthy();
    expect(screen.queryByText("Failed to load members.")).toBeNull();
    expect(reads).toBe(before + 1);
  });
});

type Answer = () => Response | Promise<Response>;

const people = () =>
  Response.json([
    { id: "ada", name: "Ada", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } },
    { id: "bob", name: "Bob", email: "bob@example.com", invited: false, teams: [], role: { id: "role-member", name: "Member", system: "member" } },
  ]);

/**
 * Members on a live brain for ada, the Owner, with Bob joined. `members` answers
 * GET /api/members, `invite` POST /api/members and `reset` POST /api/members/bob/reset-link. With a passkey
 * the step-up prompts for it, else the server names the password.
 */
function linkBrain(answers: { members?: Answer; invite?: Answer; reset?: Answer; passkey?: boolean }) {
  const posts: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input, init) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (method === "POST") posts.push(path);
      if (path === "/api/session") return Response.json({ user_id: "ada", has_password: true, sign_in_method: "password" });
      if (path === "/api/roles") {
        return Response.json([
          { id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage", "teams:manage", "roles:manage"], members: 1 },
          { id: "role-member", name: "Member", system: "member", permissions: ["task:view"], members: 1 },
        ]);
      }
      if (path === "/api/teams") return Response.json([]);
      if (path === "/api/members" && method === "POST") return (answers.invite ?? (() => Response.json({ token: "invite-token" })))();
      if (path === "/api/members/bob/reset-link") return (answers.reset ?? (() => Response.json({ token: "reset-token" })))();
      if (path === "/api/members") return (answers.members ?? people)();
      if (path === "/api/passkeys/step-up/options") {
        return answers.passkey ? Response.json({ publicKey: {} }) : Response.json({ error: "use password" }, { status: 409 });
      }
      if (path === "/api/workspace") return Response.json({ name: "Northwind" });
      if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
        return Response.json([]);
      }
      return Response.json({ error: "not found" }, { status: 404 });
    }),
  );
  return posts;
}

const stale = () => Response.json({ error: "sign in again" }, { status: 403 });

function typeInvite() {
  fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ned@example.com" } });
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Ned" } });
  chooseOption("Invite role", "Member");
  fireEvent.click(screen.getByRole("button", { name: "Invite" }));
}

function expectNoLink() {
  expect(screen.queryByLabelText("Invite link")).toBeNull();
  expect(document.body.textContent).not.toContain("/login/link#");
}

function expectInviteKept() {
  expect((screen.getByLabelText("Email") as HTMLInputElement).value).toBe("ned@example.com");
  expect((screen.getByLabelText("Name") as HTMLInputElement).value).toBe("Ned");
}

describe("live members when the read is tried again", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  /** The /admin guard's read, shared with the shell, comes first and succeeds; the page's own reads are the returned one. */
  function failingMembers() {
    const read = failingRead();
    let guarded = false;
    linkBrain({
      members: () => {
        if (guarded) return read.answer();
        guarded = true;
        return people();
      },
    });
    return read;
  }

  function expectNoMembers() {
    expect(screen.queryByText("ada@example.com")).toBeNull();
    expect(screen.queryByRole("button", { name: "Invite" })).toBeNull();
  }

  it("UPM-593 keeps the members error while Try again reads", async () => {
    const read = failingMembers();
    renderAt("/admin", createBrainApi());
    await failThenRecover("Failed to load members.", read, people, expectNoMembers);
    expect(await screen.findByText("ada@example.com")).toBeTruthy();
    expect(await screen.findByRole("button", { name: "Invite" })).toBeTruthy();
  });

  it("UPM-593 keeps a members error when there is no network", async () => {
    const read = failingMembers();
    read.next = () => Promise.reject(new TypeError("Failed to fetch"));
    renderAt("/admin", createBrainApi());
    await findLoadError("Failed to fetch");
    const release = await holdTryAgain("Failed to fetch", read, "Failed to load members.");
    expectNoMembers();

    release(people());
    expect(await screen.findByText("ada@example.com")).toBeTruthy();
    expect(screen.queryByText("Failed to load members.")).toBeNull();
  });
});

describe("UPM-532 live members when the step-up is canceled or no link comes back", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-532 8.a a canceled password dialog changes nothing and shows no link", async () => {
    const posts = linkBrain({ invite: stale });
    renderAt("/admin", createBrainApi());
    await screen.findByRole("button", { name: "Reset link" });
    typeInvite();
    const dialog = await screen.findByRole("dialog", { name: "Confirm your password" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("Nothing was changed."));
    expectInviteKept();
    expectNoLink();
    expect(posts.filter((path) => path === "/api/members")).toHaveLength(1);
  });

  it("UPM-532 8.b a canceled passkey prompt changes nothing and shows no link", async () => {
    vi.stubGlobal("PublicKeyCredential", { parseRequestOptionsFromJSON: (value: unknown) => value });
    const { platform, userAgent } = navigator;
    vi.stubGlobal("navigator", {
      platform,
      userAgent,
      credentials: { get: async () => Promise.reject(new DOMException("dismissed", "NotAllowedError")) },
    });
    const posts = linkBrain({ invite: stale, passkey: true });
    renderAt("/admin", createBrainApi());
    await screen.findByRole("button", { name: "Reset link" });
    typeInvite();

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("Nothing was changed."));
    expectInviteKept();
    expectNoLink();
    expect(posts.filter((path) => path === "/api/members")).toHaveLength(1);
  });

  it.each([
    ["a reset link answers {}", { reset: () => Response.json({}) }, "Reset link"],
    ["an invite answers an empty token", { invite: () => Response.json({ id: "ned", token: "" }) }, "Invite"],
  ] as const)("UPM-532 9.a shows no link when %s", async (_case, answers, button) => {
    linkBrain(answers);
    renderAt("/admin", createBrainApi());
    await screen.findByRole("button", { name: "Reset link" });
    if (button === "Invite") typeInvite();
    else fireEvent.click(screen.getByRole("button", { name: "Reset link" }));

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("No link came back. Try again."));
    expectNoLink();
    expect(toastRoot().textContent).not.toContain("Member invited.");
    if (button === "Invite") expectInviteKept();
  });

  it("UPM-532 9.b a new reset drops the link shown before, even when it is canceled", async () => {
    let resets = 0;
    linkBrain({ reset: () => (resets++ === 0 ? Response.json({ token: "reset-token" }) : stale()) });
    renderAt("/admin", createBrainApi());
    fireEvent.click(await screen.findByRole("button", { name: "Reset link" }));
    expect(((await screen.findByLabelText("Invite link")) as HTMLInputElement).value).toBe(
      `${window.location.origin}/login/link#reset-token`,
    );
    // A link write has no message: the link is on the page and never in the toaster.
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(toastRoot().children).toHaveLength(0);

    fireEvent.click(screen.getByRole("button", { name: "Reset link" }));
    const dialog = await screen.findByRole("dialog", { name: "Confirm your password" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));

    await waitFor(() => expect(screen.getByRole("alert").textContent).toBe("Nothing was changed."));
    expectNoLink();
  });
});

/** A live workspace where Alice is the Owner, Cy an Admin and Bob a Member, signed in as `actor`. Writes are recorded. */
function team(actor: "alice" | "cy") {
  const writes: { method: string; path: string; body: unknown }[] = [];
  const person = (id: string, name: string, role: { id: string; name: string; system: string }) => ({
    id,
    name,
    email: `${id}@example.com`,
    invited: false,
    teams: [],
    role,
  });
  const owner = { id: "role-owner", name: "Owner", system: "owner" };
  const admin = { id: "role-admin", name: "Admin", system: "admin" };
  const member = { id: "role-member", name: "Member", system: "member" };
  const fetcher = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const path = url.slice(url.indexOf("/api/"));
    const method = init?.method ?? "GET";
    if (method !== "GET") {
      writes.push({ method, path, body: init?.body ? JSON.parse(String(init.body)) : null });
      return Response.json({});
    }
    if (path === "/api/teams") return Response.json([]);
    if (path === "/api/roles") {
      return Response.json([
        { ...owner, permissions: ["members:manage", "teams:manage", "roles:manage", "owners:manage"], members: 1 },
        { ...admin, permissions: ["members:manage", "teams:manage", "roles:manage"], members: 1 },
        { ...member, permissions: ["task:view"], members: 1 },
      ]);
    }
    if (path === "/api/session") return Response.json({ user_id: actor, has_password: true, sign_in_method: "passkey" });
    if (path === "/api/passkeys") return Response.json([{ id: "passkey" }]);
    if (path === "/api/members") {
      return Response.json([person("alice", "Alice", owner), person("cy", "Cy", admin), person("bob", "Bob", member)]);
    }
    if (path === "/api/workspace") return Response.json({ name: "Northwind" });
    return new Response("missing", { status: 404 });
  }) as typeof fetch;
  return { fetcher, writes };
}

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
