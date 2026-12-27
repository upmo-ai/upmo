import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import type { ApiClient } from "./api";
import { createBrainApi } from "./brain-api";
import { createStubApi } from "../test/stub-api";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

function stubPassword(offer: boolean | (() => boolean)) {
  vi.stubGlobal(
    "fetch",
    vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>(async (input) => {
      if (String(input).includes("/api/sign-in/password")) {
        const offerPasskey = typeof offer === "function" ? offer() : offer;
        return new Response(JSON.stringify({ offer_passkey: offerPasskey }), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      if (String(input).includes("/api/session")) {
        return new Response(JSON.stringify({ sign_in_method: "password", passkey_count: 0 }), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      return new Response("", { status: 404 });
    }),
  );
}

const offerName = "Add a passkey for next time";

async function logOut() {
  act(() => {
    screen.getByRole("button", { name: /Sam Rivera/i }).click();
  });
  act(() => {
    screen.getByRole("menuitem", { name: "Log out" }).click();
  });
  expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
}

async function submitPassword() {
  fireEvent.change(await screen.findByLabelText("Email"), { target: { value: "ada@example.com" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
  act(() => {
    screen.getByRole("button", { name: /^Log in$/ }).click();
  });
}

type Get = { mediation?: string; signal?: AbortSignal };

// A browser that offers autofill. The conditional prompt stays open until it is
// aborted; the modal prompt answers with a credential. firstGetEnds makes the
// first conditional prompt end by itself, as when the person dismisses it.
function stubPasskeyBrowser(opts: { firstGetEnds?: boolean } = {}) {
  const events: string[] = [];
  const gets: Get[] = [];
  let options = 0;
  let challenge = 0;
  vi.stubGlobal("PublicKeyCredential", {
    isConditionalMediationAvailable: async () => true,
    parseRequestOptionsFromJSON: (value: unknown) => value,
  });
  const { platform, userAgent } = navigator;
  vi.stubGlobal("navigator", {
    platform,
    userAgent,
    credentials: {
      get: (request: Get) =>
        new Promise((resolve, reject) => {
          gets.push(request);
          events.push(`get ${request.mediation === "conditional" ? "conditional" : "modal"}`);
          if (request.mediation !== "conditional") {
            resolve({ toJSON: () => ({ id: "cred-1" }) });
            return;
          }
          if (opts.firstGetEnds && gets.length === 1) {
            resolve(null);
            return;
          }
          request.signal?.addEventListener("abort", () => {
            events.push("abort");
            reject(new DOMException("aborted", "AbortError"));
          });
        }),
    },
  });
  vi.stubGlobal(
    "fetch",
    vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>(async (input) => {
      const url = String(input);
      if (url.includes("/api/passkeys/sign-in/options")) {
        options += 1;
        challenge = options;
        events.push(`options ${options}`);
        return new Response(JSON.stringify({ publicKey: {} }), {
          status: 200,
          headers: { "content-type": "application/json" },
        });
      }
      if (url.includes("/api/passkeys/sign-in/finish")) {
        events.push(`finish ${challenge}`);
        return new Response(null, { status: 204 });
      }
      if (url.includes("/api/sign-in/password")) {
        return new Response("{}", { status: 401 });
      }
      return new Response("", { status: 404 });
    }),
  );
  return { events, gets, optionsRequests: () => options };
}

// A browser without autofill whose modal prompt answers with get(). Every
// passkey request goes to answer(); anything else is a 404.
function stubModalPasskey(get: () => Promise<unknown>, answer: (url: string) => Promise<Response>) {
  vi.stubGlobal("PublicKeyCredential", {
    parseRequestOptionsFromJSON: (value: unknown) => value,
    parseCreationOptionsFromJSON: (value: unknown) => value,
  });
  const { platform, userAgent } = navigator;
  vi.stubGlobal("navigator", { platform, userAgent, credentials: { get, create: get } });
  vi.stubGlobal(
    "fetch",
    vi.fn<(input: RequestInfo | URL) => Promise<Response>>(async (input) => {
      const url = String(input);
      if (url.includes("/api/passkeys/")) return answer(url);
      return new Response("", { status: 404 });
    }),
  );
}

const credential = async () => ({ toJSON: () => ({ id: "cred-1" }) });

function passkeyServer(finish: () => Response) {
  return async (url: string) => (url.endsWith("/options") ? Response.json({ publicKey: {} }) : finish());
}

async function clickButton(name: string) {
  const button = await screen.findByRole("button", { name });
  act(() => {
    button.click();
  });
}

describe("sign in", () => {
  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  });

  it("passkey offer: logs in through the password form when the server accepts it", async () => {
    const fetchMock = vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>(
      async (input) => {
        if (String(input).includes("/api/sign-in/password")) {
          return new Response(JSON.stringify({ offer_passkey: true }), {
            status: 200,
            headers: { "content-type": "application/json" },
          });
        }
        if (String(input).includes("/api/session")) {
          return new Response(JSON.stringify({ sign_in_method: "password", passkey_count: 0 }), {
            status: 200,
            headers: { "content-type": "application/json" },
          });
        }
        return new Response("", { status: 404 });
      },
    );
    vi.stubGlobal("fetch", fetchMock);
    renderAt("/login");
    fireEvent.change(await screen.findByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    act(() => {
      screen.getByRole("button", { name: /^Log in$/ }).click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(await screen.findByRole("region", { name: "Add a passkey for next time" })).toBeTruthy();
    const call = fetchMock.mock.calls.find((item) => String(item[0]).includes("/api/sign-in/password"));
    const body = JSON.parse(String(call?.[1]?.body)) as { email: string; password: string };
    expect(body).toEqual({ email: "ada@example.com", password: "correct horse battery" });
  });

  it("UPM-498 password sign-in on the brain lands signed in on Home", async () => {
    let signedIn = false;
    const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
      const url = String(input);
      if (url === "/api/sign-in/password" && init?.method === "POST") {
        signedIn = true;
        return Response.json({ offer_passkey: false });
      }
      if (url === "/api/session") {
        if (!signedIn) return Response.json({ error: "unauthorized" }, { status: 401 });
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
      if (url === "/api/workspace") return Response.json({ name: "Northwind" });
      return new Response("missing", { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);
    const history = renderAt("/login", createBrainApi());
    await submitPassword();

    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(await screen.findByRole("button", { name: /Ada Lovelace/ })).toBeTruthy();
    expect(screen.queryByText("Upmo can't reach the server.")).toBeNull();
    expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    expect(fetchMock.mock.calls.filter(([input]) => String(input) === "/api/sign-in/password")).toHaveLength(1);
  });

  it("UPM-52.1 an unsigned visit to /clip asks for sign-in, then password sign-in returns to Clip", async () => {
    let signedIn = false;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const url = String(input);
        if (url === "/api/sign-in/password" && init?.method === "POST") {
          signedIn = true;
          return Response.json({ offer_passkey: false });
        }
        if (url === "/api/session") {
          if (!signedIn) return Response.json({ error: "unauthorized" }, { status: 401 });
          return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true, passkey_count: 1 });
        }
        if (url === "/api/knowledge/folders") return Response.json([]);
        return new Response("missing", { status: 404 });
      }),
    );
    const history = renderAt("/clip", createBrainApi());
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(sessionStorage.getItem("upmo.clip.return")).toBe("/clip");

    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
    expect(history.location.pathname).toBe("/clip");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
  });

  it("UPM-535 an unsigned visit to /tasks?tab=all asks for sign-in, then password sign-in returns there", async () => {
    let signedIn = false;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const url = String(input);
        if (url === "/api/sign-in/password" && init?.method === "POST") {
          signedIn = true;
          return Response.json({ offer_passkey: false });
        }
        if (url === "/api/session") {
          if (!signedIn) return Response.json({ error: "unauthorized" }, { status: 401 });
          return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true, passkey_count: 1 });
        }
        return new Response("missing", { status: 404 });
      }),
    );
    const history = renderAt("/tasks?tab=all", createBrainApi());
    expect(await screen.findByLabelText("Email")).toBeTruthy();
    expect(history.location.pathname).toBe("/login");
    expect(sessionStorage.getItem("upmo.return")).toBe("/tasks?tab=all");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();

    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Tasks" })).toBeTruthy();
    expect(history.location.pathname).toBe("/tasks");
    expect(history.location.search).toBe("?tab=all");
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
  });

  it.each(["https://evil.example", "//evil.example", "/login", "/knowledge#secret", "/\\evil.example"])(
    "UPM-535 a stored return of %s lands on Home after password sign-in and is cleared",
    async (stored) => {
      sessionStorage.setItem("upmo.return", stored);
      stubPassword(false);
      const history = renderAt("/login");
      await submitPassword();
      expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
      expect(history.location.pathname).toBe("/");
      expect(sessionStorage.getItem("upmo.return")).toBeNull();
    },
  );

  it.each(["/knowledge", "https://evil.example"])(
    "UPM-52.1 a stored return of %s lands on Home after password sign-in",
    async (stored) => {
      sessionStorage.setItem("upmo.clip.return", stored);
      stubPassword(false);
      const history = renderAt("/login");
      await submitPassword();
      expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
      expect(history.location.pathname).toBe("/");
      expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
    },
  );

  it("UPM-52.1 the passkey button returns to Clip when the flag is /clip", async () => {
    sessionStorage.setItem("upmo.clip.return", "/clip");
    stubModalPasskey(credential, passkeyServer(() => new Response(null, { status: 204 })));
    const history = renderAt("/login");
    await clickButton("Log in with a passkey");
    expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
    expect(history.location.pathname).toBe("/clip");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
  });

  it("UPM-52.1 the autofill passkey returns to Clip when the flag is /clip", async () => {
    sessionStorage.setItem("upmo.clip.return", "/clip");
    vi.stubGlobal("PublicKeyCredential", {
      isConditionalMediationAvailable: async () => true,
      parseRequestOptionsFromJSON: (value: unknown) => value,
    });
    const { platform, userAgent } = navigator;
    vi.stubGlobal("navigator", { platform, userAgent, credentials: { get: credential } });
    vi.stubGlobal(
      "fetch",
      vi.fn<(input: RequestInfo | URL) => Promise<Response>>(async (input) => {
        const url = String(input);
        if (url.endsWith("/api/passkeys/sign-in/options")) return Response.json({ publicKey: {} });
        if (url.endsWith("/api/passkeys/sign-in/finish")) return new Response(null, { status: 204 });
        return new Response("", { status: 404 });
      }),
    );
    const history = renderAt("/login");
    expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
    expect(history.location.pathname).toBe("/clip");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
  });

  it("UPM-52.1 the link page returns to Clip when the flag is /clip", async () => {
    sessionStorage.setItem("upmo.clip.return", "/clip");
    stubModalPasskey(credential, passkeyServer(() => new Response(null, { status: 204 })));
    const history = renderAt("/login/link#tok");
    await clickButton("Create your passkey");
    expect(await screen.findByRole("heading", { level: 1, name: "Clip" })).toBeTruthy();
    expect(history.location.pathname).toBe("/clip");
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
  });

  it("stays on the page when the password is wrong", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<() => Promise<Response>>(async () => new Response("{}", { status: 401 })),
    );
    renderAt("/login");
    fireEvent.change(await screen.findByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "not the password" } });
    act(() => {
      screen.getByRole("button", { name: /^Log in$/ }).click();
    });
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Email or password is wrong.");
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });

  it("puts Log in under the password and keeps the passkey as the other choice", async () => {
    vi.stubEnv("VITE_VERSION", "");
    renderAt("/login");
    const brand = await screen.findByRole("link", { name: "Upmo" });
    expect(brand.getAttribute("href")).toBe("/login");
    expect(brand.querySelector('svg[aria-hidden="true"]')).toBeTruthy();
    expect(brand.querySelector("img")).toBeNull();
    expect(screen.getAllByRole("link")[0]?.textContent).toBe("Skip to content");
    const password = screen.getByLabelText("Password");
    const logIn = screen.getByRole("button", { name: /^Log in$/ });
    const passkey = screen.getByRole("button", { name: "Log in with a passkey" });
    expect(passkey.querySelector("svg")).toBeTruthy();
    expect(password.compareDocumentPosition(logIn) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(logIn.compareDocumentPosition(passkey) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Use a password instead" })).toBeNull();
    expect(screen.getByRole("link", { name: "Terms of use" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Privacy policy" })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    act(() => {
      passkey.click();
    });
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Try again.");
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    stubPassword(true);
    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Upmo" }).getAttribute("href")).toBe("/");
    });
    expect(screen.getByTestId("theme-switch")).toBeTruthy();
    expect(screen.getByText("dev")).toBeTruthy();

    act(() => {
      screen.getByRole("button", { name: /Sam Rivera/i }).click();
    });
    act(() => {
      screen.getByRole("menuitem", { name: "Log out" }).click();
    });
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  });

  it("uses the same agreement on the one-time link page", async () => {
    renderAt("/login/link");
    const create = await screen.findByRole("button", { name: "Create your passkey" });
    expect(create.querySelector("svg")).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1, name: "Create your passkey" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Terms of use" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Privacy policy" })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });

  it("keeps the one-time link page when the session is empty", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<(input: RequestInfo | URL) => Promise<Response>>(async (input) => {
        if (String(input).includes("/api/session")) {
          return new Response(JSON.stringify({ error: "unauthorized" }), {
            status: 401,
            headers: { "content-type": "application/json" },
          });
        }
        return new Response("", { status: 404 });
      }),
    );
    renderAt("/login/link");
    expect(await screen.findByRole("heading", { level: 1, name: "Create your passkey" })).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole("heading", { level: 1, name: "Create your passkey" })).toBeTruthy();
    });
    expect(screen.queryByRole("button", { name: /^Log in$/ })).toBeNull();
  });

  it("sends the logo home when a live session exists", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<() => Promise<Response>>(async () => new Response("{}", { status: 200 })),
    );
    renderAt("/terms");
    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Upmo" }).getAttribute("href")).toBe("/");
    });
  });

  it("opens the terms and the privacy policy from the agreement", async () => {
    renderAt("/login");
    const terms = await screen.findByRole("link", { name: "Terms of use" });
    act(() => {
      terms.click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Terms of use" })).toBeTruthy();
    expect(screen.getByRole("heading", { level: 2, name: "Your account" })).toBeTruthy();
    expect(screen.getByText(/Upmo does not claim ownership/)).toBeTruthy();
    act(() => {
      screen.getByRole("link", { name: "Back to log in" }).click();
    });
    const privacy = await screen.findByRole("link", { name: "Privacy policy" });
    act(() => {
      privacy.click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Privacy policy" })).toBeTruthy();
    expect(screen.getByRole("heading", { level: 2, name: "How you log in" })).toBeTruthy();
    expect(screen.getByText(/does not sell personal information/)).toBeTruthy();
  });

  it("passkey offer: shows only after a password sign-in, and only once", async () => {
    let posts = 0;
    stubPassword(() => {
      posts += 1;
      return posts === 1;
    });
    renderAt("/login");
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Add a passkey for next time" })).toBeNull();
    await submitPassword();
    expect(await screen.findByRole("region", { name: "Add a passkey for next time" })).toBeTruthy();

    act(() => {
      screen.getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: "Add a passkey for next time" })).toBeNull();
    });

    act(() => {
      screen.getByRole("button", { name: /Sam Rivera/i }).click();
    });
    act(() => {
      screen.getByRole("menuitem", { name: "Log out" }).click();
    });
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    await expect(
      screen.findByRole("region", { name: "Add a passkey for next time" }, { timeout: 300 }),
    ).rejects.toThrow(/Add a passkey for next time/);
  });

  it("passkey offer: dismissed, a reload keeps it hidden", async () => {
    stubPassword(true);
    renderAt("/login");
    await submitPassword();
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });

    cleanup();
    renderAt("/");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    await expect(screen.findByRole("region", { name: offerName }, { timeout: 300 })).rejects.toThrow(
      /Add a passkey for next time/,
    );
  });

  it("passkey offer: dismissed, signing in again with offer_passkey true shows it again", async () => {
    stubPassword(true);
    renderAt("/login");
    await submitPassword();
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });

    await logOut();
    await submitPassword();
    expect(await screen.findByRole("region", { name: offerName })).toBeTruthy();
  });

  it("passkey offer: dismissed, signing in again with offer_passkey false stays hidden", async () => {
    let posts = 0;
    stubPassword(() => {
      posts += 1;
      return posts === 1;
    });
    renderAt("/login");
    await submitPassword();
    const offer = await screen.findByRole("region", { name: offerName });
    act(() => {
      within(offer).getByRole("button", { name: "Not now" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: offerName })).toBeNull();
    });

    await logOut();
    await submitPassword();
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    await expect(screen.findByRole("region", { name: offerName }, { timeout: 300 })).rejects.toThrow(
      /Add a passkey for next time/,
    );
  });

  it("passkey offer: adds a passkey when the offer is accepted", async () => {
    stubPassword(true);
    renderAt("/login");
    await submitPassword();
    const offer = await screen.findByRole("region", { name: "Add a passkey for next time" });
    act(() => {
      within(offer).getByRole("button", { name: "Add passkey" }).click();
    });
    await waitFor(() => {
      expect(screen.queryByRole("region", { name: "Add a passkey for next time" })).toBeNull();
    });

    act(() => {
      screen.getByRole("button", { name: /Sam Rivera/i }).click();
    });
    act(() => {
      screen.getByRole("menuitem", { name: "Security" }).click();
    });
    expect(await screen.findByText("This device")).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Add a passkey for next time" })).toBeNull();
  });

  it("keeps the autofill request alive after a wrong password", async () => {
    const browser = stubPasskeyBrowser();
    renderAt("/login");
    await waitFor(() => {
      expect(browser.gets).toHaveLength(1);
    });
    expect(browser.optionsRequests()).toBe(1);

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "wrong password" } });
    act(() => {
      screen.getByRole("button", { name: /^Log in$/ }).click();
    });
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Email or password is wrong.");
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(browser.optionsRequests()).toBe(1);
    expect(browser.gets).toHaveLength(1);
    expect(browser.gets[0]?.signal?.aborted).toBe(false);
  });

  it("asks for the autofill again after a wrong password once the first request has ended", async () => {
    const browser = stubPasskeyBrowser({ firstGetEnds: true });
    renderAt("/login");
    await waitFor(() => {
      expect(browser.gets).toHaveLength(1);
    });
    await waitFor(() => {
      expect(browser.optionsRequests()).toBe(1);
    });
    await new Promise((resolve) => setTimeout(resolve, 50));

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "wrong password" } });
    act(() => {
      screen.getByRole("button", { name: /^Log in$/ }).click();
    });
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Email or password is wrong.");
    await waitFor(() => {
      expect(browser.gets).toHaveLength(2);
    });
    expect(browser.optionsRequests()).toBe(2);
  });

  it("ends the autofill request before the passkey button asks for its own and finishes on that one", async () => {
    const browser = stubPasskeyBrowser();
    renderAt("/login");
    await waitFor(() => {
      expect(browser.gets).toHaveLength(1);
    });

    act(() => {
      screen.getByRole("button", { name: "Log in with a passkey" }).click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(browser.events).toEqual(["options 1", "get conditional", "abort", "options 2", "get modal", "finish 2"]);
  });

  it("says how long to wait when the server answers 429 with Retry-After", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<() => Promise<Response>>(
        async () => new Response("{}", { status: 429, headers: { "retry-after": "12" } }),
      ),
    );
    renderAt("/login");
    fireEvent.change(await screen.findByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    act(() => {
      screen.getByRole("button", { name: /^Log in$/ }).click();
    });
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Try again in 12 seconds.");
  });

  it("keeps the plain message when a 429 names no wait", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<() => Promise<Response>>(async () => new Response("{}", { status: 429 })),
    );
    renderAt("/login");
    fireEvent.change(await screen.findByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    act(() => {
      screen.getByRole("button", { name: /^Log in$/ }).click();
    });
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Try again.");
  });

  it.each([
    ["the browser answers NotAllowedError", async () => Promise.reject(new DOMException("denied", "NotAllowedError"))],
    ["the browser answers AbortError", async () => Promise.reject(new DOMException("aborted", "AbortError"))],
    ["the prompt returns no credential", async () => null],
  ])("passkey sign-in: says the prompt was canceled when %s", async (_case, get) => {
    stubModalPasskey(get, passkeyServer(() => new Response(null, { status: 204 })));
    renderAt("/login");
    await clickButton("Log in with a passkey");
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "The passkey prompt was canceled. Try again.",
    );
  });

  it("passkey sign-in: says the passkey was not accepted when finish answers 401", async () => {
    stubModalPasskey(credential, passkeyServer(() => Response.json({ error: "unauthorized" }, { status: 401 })));
    renderAt("/login");
    await clickButton("Log in with a passkey");
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "That passkey was not accepted. Use another passkey or sign in with email.",
    );
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });

  it.each([
    ["the network fails", async () => Promise.reject(new TypeError("network"))],
    ["finish answers 500", passkeyServer(() => new Response("{}", { status: 500 }))],
  ])("passkey sign-in: says Try again. when %s", async (_case, answer) => {
    stubModalPasskey(credential, answer);
    renderAt("/login");
    await clickButton("Log in with a passkey");
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "Try again.");
  });

  it.each(["NotAllowedError", "AbortError"])(
    "link page: says the prompt was canceled when the browser answers %s",
    async (name) => {
      stubModalPasskey(
        async () => Promise.reject(new DOMException("no passkey", name)),
        passkeyServer(() => new Response(null, { status: 204 })),
      );
      renderAt("/login/link#tok");
      await clickButton("Create your passkey");
      expect(await screen.findByRole("alert")).toHaveProperty(
        "textContent",
        "The passkey prompt was canceled. Try again.",
      );
    },
  );

  it("UPM-540 password sign-in: says single sign-on is required when the server answers 403 sso required", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<() => Promise<Response>>(async () => Response.json({ error: "sso required" }, { status: 403 })),
    );
    renderAt("/login");
    await submitPassword();
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "Single sign-on is required for this workspace.",
    );
  });

  it("UPM-540 passkey sign-in: says single sign-on is required when finish answers 403 sso required", async () => {
    stubModalPasskey(credential, passkeyServer(() => Response.json({ error: "sso required" }, { status: 403 })));
    renderAt("/login");
    await clickButton("Log in with a passkey");
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "Single sign-on is required for this workspace.",
    );
  });

  // A credential with no toJSON: the browser cannot send it, so passkeys.ts throws "unsupported".
  const oldCredential = async () => ({});

  it("UPM-540 passkey sign-in: says the browser does not support passkeys", async () => {
    stubModalPasskey(oldCredential, passkeyServer(() => new Response(null, { status: 204 })));
    renderAt("/login");
    await clickButton("Log in with a passkey");
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "This browser does not support passkeys.");
  });

  it("UPM-540 link page: says the browser does not support passkeys", async () => {
    stubModalPasskey(oldCredential, passkeyServer(() => new Response(null, { status: 204 })));
    renderAt("/login/link#tok");
    await clickButton("Create your passkey");
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "This browser does not support passkeys.");
  });

  it("link page: says the link cannot be used when the server answers 400", async () => {
    stubModalPasskey(credential, async () => Response.json({ error: "invalid link" }, { status: 400 }));
    renderAt("/login/link#tok");
    await clickButton("Create your passkey");
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      "This link cannot be used. Ask for a new one.",
    );
  });
});
