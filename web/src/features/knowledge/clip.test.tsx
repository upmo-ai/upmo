import { QueryClient } from "@tanstack/react-query";
import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

const NOTES = "01990000-0000-7000-8000-0000000000e1";
const SHARED = "01990000-0000-7000-8000-0000000000e2";
const ARCHIVE = "01990000-0000-7000-8000-0000000000e3";

const notes = { id: NOTES, name: "Notes", source_count: 0, updated_at: "2026-12-19T09:00:00Z", can_edit: true };
const shared = { id: SHARED, name: "Shared", source_count: 3, updated_at: "2026-12-19T09:00:00Z", can_edit: false };
const archive = { id: ARCHIVE, name: "Archive", source_count: 1, updated_at: "2026-12-19T09:00:00Z", can_edit: true };
const folderRows = [notes, shared];

const pageClip = { url: "https://example.com/page", title: "Page", markdown: "Hello clip." };
const created = { id: "src-1", revision: 1, chunks: 1, skipped: false };

const WAITING = "Waiting for Pounce to send a clip.";

function renderAt(path: string, client: ApiClient) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

type Answer = () => Response | Promise<Response>;

/** A signed-in brain. Every request is logged as method, path and body. */
function signedInBrain(answers: { folders?: Answer; clip?: Answer; signIn?: () => void } = {}) {
  const calls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input, init) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      calls.push(`${method} ${url}${typeof init?.body === "string" ? ` ${init.body}` : ""}`);
      if (url === "/api/sign-in/password" && method === "POST") {
        answers.signIn?.();
        return Response.json({ offer_passkey: false });
      }
      if (url === "/api/session") {
        return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true, passkey_count: 1 });
      }
      if (url === "/api/members") {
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
      if (url === "/api/roles") return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: [] }]);
      if (url === "/api/workspace") return Response.json({ name: "Northwind" });
      if (url === "/api/knowledge/folders") return answers.folders ? answers.folders() : Response.json(folderRows);
      if (method === "POST" && /^\/api\/knowledge\/folders\/[^/]+\/sources\/clip$/.test(url)) {
        return answers.clip ? answers.clip() : Response.json(created, { status: 201 });
      }
      if (/^\/api\/knowledge\/folders\/[^/]+\/sources$/.test(url)) return Response.json([]);
      return new Response("missing", { status: 404 });
    }),
  );
  return calls;
}

function clipPosts(calls: string[]) {
  return calls.filter((call) => call.startsWith("POST /api/knowledge/"));
}

function message(data: unknown, from: { origin?: string; source?: MessageEventSource | null } = {}) {
  return new MessageEvent("message", {
    data,
    origin: from.origin ?? window.location.origin,
    source: from.source === undefined ? window : from.source,
  });
}

/** Pounce's message, sent on the page's own window from the page's own origin. */
function sendClip(clip: unknown) {
  act(() => {
    window.dispatchEvent(message({ source: "pounce", type: "clip", version: 1, clip }));
  });
}

function folderOptions() {
  const listbox = screen.getByRole("listbox", { name: "Folder", hidden: true });
  return within(listbox)
    .getAllByRole("option", { hidden: true })
    .map((option) => option.textContent);
}

function spyPosts() {
  const posted = vi.spyOn(window, "postMessage").mockImplementation(() => undefined);
  return {
    posted,
    ready: () => posted.mock.calls.filter(([data]) => (data as { type?: unknown }).type === "clip-ready").length,
  };
}

function saveButton() {
  return screen.getByRole("button", { name: "Save" });
}

function clickSave() {
  act(() => {
    saveButton().click();
  });
}

/** Opens /clip on a live brain and waits until the folders are loaded and the Save button is drawn. */
async function openClip() {
  expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
  await screen.findByRole("button", { name: "Save" });
}

async function submitPassword() {
  fireEvent.change(await screen.findByLabelText("Email"), { target: { value: "ada@example.com" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
  act(() => {
    screen.getByRole("button", { name: /^Log in$/ }).click();
  });
}

describe("Clip page", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("UPM-52.1 takes a Pounce clip, saves it to the chosen folder and says where", async () => {
    const calls = signedInBrain();
    const posted = vi.spyOn(window, "postMessage").mockImplementation(() => undefined);
    const history = renderAt("/clip", createBrainApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
    expect(screen.getByText(WAITING)).toBeTruthy();
    await waitFor(() => {
      expect(posted).toHaveBeenCalledWith({ source: "upmo", type: "clip-ready", version: 1 }, window.location.origin);
    });
    const save = screen.getByRole("button", { name: "Save" });
    expect(save.hasAttribute("disabled")).toBe(true);
    expect(folderOptions()).toEqual(["Notes"]);

    sendClip(pageClip);
    expect(await screen.findByText("Page")).toBeTruthy();
    expect(screen.getByText("https://example.com/page")).toBeTruthy();
    expect(screen.getByText("Hello clip.")).toBeTruthy();
    expect(screen.queryByText(WAITING)).toBeNull();
    expect(calls.filter((call) => call.startsWith("POST"))).toEqual([]);

    act(() => {
      screen.getByRole("button", { name: "Save" }).click();
    });
    const saved = await screen.findByText("Saved to Notes.");
    expect(saved.textContent).toBe("Saved to Notes.");
    expect(calls.filter((call) => call.startsWith("POST"))).toEqual([
      `POST /api/knowledge/folders/${NOTES}/sources/clip {"url":"https://example.com/page","title":"Page","markdown":"Hello clip."}`,
    ]);
    expect(posted).toHaveBeenCalledWith(
      { source: "upmo", type: "clip-saved", version: 1, id: "src-1", revision: 1, skipped: false },
      window.location.origin,
    );

    act(() => {
      screen.getByRole("button", { name: "Open folder" }).click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Notes" })).toBeTruthy();
    expect(history.location.pathname).toBe(`/knowledge/${NOTES}`);
  });

  it("UPM-52.1 shows clip markdown and URL as text, never as an image or a link", async () => {
    signedInBrain();
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip({ ...pageClip, markdown: "<img src=x onerror=alert(1)>" });
    expect((await screen.findByText("<img src=x onerror=alert(1)>")).textContent).toBe("<img src=x onerror=alert(1)>");
    expect(document.querySelector("img")).toBeNull();
    expect(screen.getByText("https://example.com/page").closest("a")).toBeNull();
  });

  const pounce = { source: "pounce", type: "clip", version: 1, clip: pageClip };
  it("UPM-52.1 ignores every message that is not a valid same-window Pounce clip and keeps asking for one", async () => {
    const rejected: [string, MessageEvent][] = [
      ["another origin", message(pounce, { origin: "https://evil.example" })],
      ["no window", message(pounce, { source: null })],
      ["not an object", message("clip")],
      ["source upmo", message({ ...pounce, source: "upmo" })],
      ["type clip-ready", message({ ...pounce, type: "clip-ready" })],
      ["version 2", message({ ...pounce, version: 2 })],
      ["version \"1\"", message({ ...pounce, version: "1" })],
      ["no clip", message({ source: "pounce", type: "clip", version: 1 })],
      ["a number url", message({ ...pounce, clip: { ...pageClip, url: 1 } })],
      ["a null title", message({ ...pounce, clip: { ...pageClip, title: null } })],
      ["a missing markdown", message({ ...pounce, clip: { url: pageClip.url, title: pageClip.title } })],
    ];
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    const calls = signedInBrain();
    const posts = spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    expect(posts.ready()).toBe(1);

    for (const [index, [name, event]] of rejected.entries()) {
      act(() => {
        window.dispatchEvent(event);
      });
      expect({ name, waiting: screen.queryByText(WAITING) !== null, page: screen.queryByText("Page") }).toEqual({
        name,
        waiting: true,
        page: null,
      });
      expect(saveButton().hasAttribute("disabled")).toBe(true);
      act(() => {
        vi.advanceTimersByTime(1000);
      });
      expect({ name, ready: posts.ready() }).toEqual({ name, ready: index + 2 });
    }
    expect(clipPosts(calls)).toEqual([]);
  });

  it("UPM-52.1 keeps the first clip when a second one comes later or in the same turn", async () => {
    signedInBrain();
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip(pageClip);
    expect(await screen.findByText("Page")).toBeTruthy();
    sendClip({ ...pageClip, title: "Other", markdown: "Other text." });
    expect(screen.getByText("Page")).toBeTruthy();
    expect(screen.queryByText("Other")).toBeNull();
    expect(screen.queryByText("Other text.")).toBeNull();

    cleanup();
    renderAt("/clip", createBrainApi());
    await openClip();
    act(() => {
      window.dispatchEvent(message(pounce));
      window.dispatchEvent(message({ ...pounce, clip: { ...pageClip, title: "Other", markdown: "Other text." } }));
    });
    expect(await screen.findByText("Page")).toBeTruthy();
    expect(screen.queryByText("Other")).toBeNull();
    expect(screen.queryByText("Other text.")).toBeNull();
  });

  it("UPM-52.1 posts clip-ready once a second, at most 60 times", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    signedInBrain();
    const posts = spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    expect(posts.ready()).toBe(1);
    act(() => {
      vi.advanceTimersByTime(999);
    });
    expect(posts.ready()).toBe(1);
    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(posts.ready()).toBe(2);
    act(() => {
      vi.advanceTimersByTime(58_000);
    });
    expect(posts.ready()).toBe(60);
    act(() => {
      vi.advanceTimersByTime(10_000);
    });
    expect(posts.ready()).toBe(60);
    expect(posts.posted.mock.calls.every(([, origin]) => origin === window.location.origin)).toBe(true);
  });

  it("UPM-52.1 stops clip-ready once a clip is accepted", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    signedInBrain();
    const posts = spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(posts.ready()).toBe(3);
    sendClip(pageClip);
    act(() => {
      vi.advanceTimersByTime(5000);
    });
    expect(posts.ready()).toBe(3);
  });

  it("UPM-52.1 stops clip-ready when the page goes away", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    signedInBrain();
    const posts = spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    expect(posts.ready()).toBe(1);
    cleanup();
    act(() => {
      vi.advanceTimersByTime(5000);
    });
    expect(posts.ready()).toBe(1);
  });

  it("UPM-52.1 sends one POST for two Save clicks while the first is held", async () => {
    let release = () => {};
    const calls = signedInBrain({
      clip: () =>
        new Promise<Response>((resolve) => {
          release = () => resolve(Response.json(created, { status: 201 }));
        }),
    });
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip(pageClip);
    act(() => {
      saveButton().click();
      saveButton().click();
    });
    await waitFor(() => expect(clipPosts(calls)).toHaveLength(1));
    clickSave();
    act(() => {
      release();
    });
    expect(await screen.findByText("Saved to Notes.")).toBeTruthy();
    expect(clipPosts(calls)).toHaveLength(1);
  });

  it("UPM-52.1 says where a skipped clip is and tells Pounce it was skipped", async () => {
    signedInBrain({ clip: () => Response.json({ ...created, skipped: true }) });
    const posts = spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip(pageClip);
    clickSave();
    expect((await screen.findByText("Saved to Notes.")).textContent).toBe("Saved to Notes.");
    expect(posts.posted).toHaveBeenCalledWith(
      { source: "upmo", type: "clip-saved", version: 1, id: "src-1", revision: 1, skipped: true },
      window.location.origin,
    );
  });

  it.each([
    [400, "the knowledge input was refused"],
    [403, "unauthorized"],
    [500, "knowledge"],
  ])("UPM-52.1 a Save that answers %i shows %s, keeps the clip and can be sent again", async (status, error) => {
    let fail = true;
    const calls = signedInBrain({
      clip: () => (fail ? Response.json({ error }, { status }) : Response.json(created, { status: 201 })),
    });
    const posts = spyPosts();
    const history = renderAt("/clip", createBrainApi());
    await openClip();
    sendClip(pageClip);
    clickSave();

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(error);
    expect(screen.getAllByText(error)).toHaveLength(1);
    expect(screen.getByText("Page")).toBeTruthy();
    expect(screen.getByText("Hello clip.")).toBeTruthy();
    await waitFor(() => expect(saveButton().hasAttribute("disabled")).toBe(false));
    expect(history.location.pathname).toBe("/clip");
    expect(clipPosts(calls)).toHaveLength(1);
    expect(posts.posted.mock.calls.some(([data]) => (data as { type?: unknown }).type === "clip-saved")).toBe(false);

    fail = false;
    clickSave();
    expect(await screen.findByText("Saved to Notes.")).toBeTruthy();
    expect(screen.queryByText(error)).toBeNull();
    expect(clipPosts(calls)).toHaveLength(2);
  });

  it("UPM-52.1 a Save that answers 401 asks for sign-in and comes back to Clip", async () => {
    const calls = signedInBrain({ clip: () => Response.json({ error: "unauthorized" }, { status: 401 }) });
    spyPosts();
    const history = renderAt("/clip", createBrainApi());
    await openClip();
    sendClip(pageClip);
    clickSave();

    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(history.location.pathname).toBe("/login");
    expect(sessionStorage.getItem("upmo.clip.return")).toBe("/clip");
    expect(clipPosts(calls)).toHaveLength(1);
  });

  it.each([
    ["131073 ASCII bytes", "a".repeat(131073)],
    ["65537 copies of é, 131074 UTF-8 bytes", "é".repeat(65537)],
  ])("UPM-52.1 refuses markdown of %s without a POST", async (_case, markdown) => {
    const calls = signedInBrain();
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip({ ...pageClip, markdown });
    clickSave();
    expect((await screen.findByRole("alert")).textContent).toBe("This clip is over 128 KiB.");
    expect(clipPosts(calls)).toEqual([]);
    expect(saveButton().hasAttribute("disabled")).toBe(false);
  });

  it("UPM-52.1 saves markdown of exactly 131072 UTF-8 bytes", async () => {
    const calls = signedInBrain();
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip({ ...pageClip, markdown: "é".repeat(65536) });
    clickSave();
    expect(await screen.findByText("Saved to Notes.")).toBeTruthy();
    expect(clipPosts(calls)).toHaveLength(1);
  });

  it.each([
    ["empty markdown", { markdown: "" }, "Paste some Markdown."],
    ["blank markdown", { markdown: "   " }, "Paste some Markdown."],
    ["a javascript: url", { url: "javascript:alert(1)" }, "Enter a web address that starts with http:// or https://."],
    ["an ftp url", { url: "ftp://example.com/x" }, "Enter a web address that starts with http:// or https://."],
  ])("UPM-52.1 refuses a clip with %s without a POST", async (_case, change, sentence) => {
    const calls = signedInBrain();
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    sendClip({ ...pageClip, ...change });
    clickSave();
    expect((await screen.findByRole("alert")).textContent).toBe(sentence);
    expect(clipPosts(calls)).toEqual([]);
  });

  it.each([
    ["the Notes id", "Notes", NOTES],
    ["a view-only folder", "Archive", SHARED],
    ["a folder that is gone", "Archive", "01990000-0000-7000-8000-0000000000ff"],
    ["nothing", "Archive", null],
  ])("UPM-52.1 a remembered folder of %s preselects %s", async (_case, name, stored) => {
    if (stored) localStorage.setItem("upmo.clip.folder", stored);
    const calls = signedInBrain({ folders: () => Response.json([archive, notes, shared]) });
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    expect((screen.getByRole("combobox", { name: "Folder" }) as HTMLInputElement).value).toBe(name);
    sendClip(pageClip);
    clickSave();
    expect(await screen.findByText(`Saved to ${name}.`)).toBeTruthy();
    expect(clipPosts(calls)[0]).toMatch(new RegExp(`^POST /api/knowledge/folders/${name === "Notes" ? NOTES : ARCHIVE}/sources/clip `));
  });

  it("UPM-52.1 remembers the saved folder and reads the knowledge folders again", async () => {
    const invalidate = vi.spyOn(QueryClient.prototype, "invalidateQueries");
    const calls = signedInBrain();
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    const reads = () => calls.filter((call) => call === "GET /api/knowledge/folders").length;
    const before = reads();
    sendClip(pageClip);
    clickSave();
    expect(await screen.findByText("Saved to Notes.")).toBeTruthy();
    expect(localStorage.getItem("upmo.clip.folder")).toBe(NOTES);
    expect(reads()).toBe(before + 1);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["knowledge", "folders"] });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["knowledge", "sources", NOTES] });
  });

  it("UPM-52.1 says there is no folder to add to when every folder is view-only", async () => {
    const calls = signedInBrain({ folders: () => Response.json([shared]) });
    spyPosts();
    renderAt("/clip", createBrainApi());
    await openClip();
    expect(screen.getByText("You have no folder you can add to.").textContent).toBe("You have no folder you can add to.");
    sendClip(pageClip);
    expect(await screen.findByText("Page")).toBeTruthy();
    expect(saveButton().hasAttribute("disabled")).toBe(true);
    clickSave();
    expect(clipPosts(calls)).toEqual([]);
  });

  it("UPM-52.1 a folder read that fails shows the error and Retry and does not post clip-ready", async () => {
    let fail = true;
    signedInBrain({
      folders: () => (fail ? Response.json({ error: "knowledge" }, { status: 500 }) : Response.json(folderRows)),
    });
    const posts = spyPosts();
    renderAt("/clip", createBrainApi());
    expect((await screen.findByRole("alert")).textContent).toBe("knowledge");
    const retry = screen.getByRole("button", { name: "Retry" });
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(posts.ready()).toBe(0);

    fail = false;
    act(() => {
      retry.click();
    });
    await screen.findByRole("button", { name: "Save" });
    await waitFor(() => expect(posts.ready()).toBe(1));
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it("UPM-52.1 a folder read that answers 401 on /clip asks for sign-in and comes back to Clip", async () => {
    let expired = true;
    signedInBrain({
      folders: () => (expired ? Response.json({ error: "unauthorized" }, { status: 401 }) : Response.json(folderRows)),
      signIn: () => {
        expired = false;
      },
    });
    spyPosts();
    const history = renderAt("/clip", createBrainApi());
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(sessionStorage.getItem("upmo.clip.return")).toBe("/clip");

    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
    expect(history.location.pathname).toBe("/clip");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
  });

  it("UPM-535 a folder read that answers 401 on /knowledge signs in back to Knowledge", async () => {
    let expired = true;
    signedInBrain({
      folders: () => (expired ? Response.json({ error: "unauthorized" }, { status: 401 }) : Response.json(folderRows)),
      signIn: () => {
        expired = false;
      },
    });
    const history = renderAt("/knowledge", createBrainApi());
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
    expect(sessionStorage.getItem("upmo.return")).toBe("/knowledge");

    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Knowledge" })).toBeTruthy();
    expect(history.location.pathname).toBe("/knowledge");
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
  });
});

describe("Clip stub", () => {
  it("UPM-52.1 adds a clip, skips the same text, revises new text and refuses the URL in another folder", async () => {
    const api = createStubApi().knowledge;
    const first = await api.sources.addClip("folder-product", pageClip);
    expect(first).toEqual({ id: first.id, revision: 1, chunks: 1, skipped: false });
    expect(await api.sources.addClip("folder-product", pageClip)).toEqual({ id: first.id, revision: 1, chunks: 1, skipped: true });
    expect(await api.sources.addClip("folder-product", { ...pageClip, markdown: "New text." })).toEqual({
      id: first.id,
      revision: 2,
      chunks: 1,
      skipped: false,
    });
    const row = (await api.sources.list("folder-product")).find((item) => item.id === first.id);
    expect(row).toMatchObject({ title: "Page", kind: "clip", source_ref: "https://example.com/page", provenance: "web", status: "ready", revision: 2 });
    await expect(api.sources.addClip("folder-policies", pageClip)).rejects.toThrow("the knowledge input was refused");
  });

  it("UPM-52.1 identifies a clip by its normalized URL, as the server does", async () => {
    const api = createStubApi().knowledge;
    const first = await api.sources.addClip("folder-product", { ...pageClip, url: " https://EXAMPLE.com/page#one " });
    expect(await api.sources.addClip("folder-product", pageClip)).toEqual({ id: first.id, revision: 1, chunks: 1, skipped: true });
    expect(await api.sources.addClip("folder-product", { ...pageClip, url: "HTTPS://example.com:443/page", markdown: "New text." })).toEqual({
      id: first.id,
      revision: 2,
      chunks: 1,
      skipped: false,
    });
    const rows = (await api.sources.list("folder-product")).filter((item) => item.kind === "clip");
    expect(rows.map((item) => item.source_ref)).toEqual(["https://example.com/page"]);
    await expect(api.sources.addClip("folder-policies", { ...pageClip, url: "https://Example.com/page#two" })).rejects.toThrow(
      "the knowledge input was refused",
    );

    const bare = await api.sources.addClip("folder-policies", { ...pageClip, url: "http://Docs.example.com:80" });
    expect((await api.sources.list("folder-policies")).find((item) => item.id === bare.id)?.source_ref).toBe("http://docs.example.com/");

    for (const url of ["", "   ", "ftp://example.com/x", "javascript:alert(1)", "not a url"]) {
      await expect(api.sources.addClip("folder-legal", { ...pageClip, url })).rejects.toThrow("the knowledge input was refused");
    }
    expect((await api.sources.list("folder-legal")).filter((item) => item.kind === "clip")).toEqual([]);
  });
});
