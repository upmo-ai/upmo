import { useMantineColorScheme, useMantineTheme } from "@mantine/core";
import { upmoTheme } from "@upmo-ai/theme";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { createMemoryHistory } from "@tanstack/react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App, shouldRetryQuery } from "./App";
import { BrainError } from "./app/api";
import { AppProviders, themeStorageKey } from "./theme";
import { createStubApi } from "./test/stub-api";

function SchemeValue() {
  const { colorScheme } = useMantineColorScheme();
  return <span data-testid="color-scheme">{colorScheme}</span>;
}

function renderApp() {
  render(
    <AppProviders>
      <SchemeValue />
      <App client={createStubApi()} />
    </AppProviders>,
  );
}

function choose(name: "Light" | "Dark" | "High contrast" | "System") {
  const radio = within(screen.getByTestId("theme-switch")).getByRole("radio", { name });
  act(() => {
    radio.click();
  });
}

function prefer(...features: string[]) {
  const layout = window.matchMedia;
  window.matchMedia = (query: string): MediaQueryList =>
    ({
      matches: features.some((feature) => query.includes(feature)) || layout(query).matches,
      media: query,
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    }) as MediaQueryList;
}

describe("App", () => {
  let matchMedia: typeof window.matchMedia;

  beforeEach(() => {
    localStorage.clear();
    document.documentElement.removeAttribute("data-theme");
    document.documentElement.removeAttribute("data-mantine-color-scheme");
    matchMedia = window.matchMedia;
  });

  afterEach(() => {
    cleanup();
    window.matchMedia = matchMedia;
  });

  it("renders the home heading and the four theme choices", async () => {
    renderApp();
    expect(await screen.findByRole("heading", { name: "Home" })).toBeTruthy();
    const themeSwitch = screen.getByTestId("theme-switch");
    expect(within(themeSwitch).getAllByRole("radio").map((radio) => radio.getAttribute("value"))).toEqual([
      "light",
      "dark",
      "hc",
      "system",
    ]);
    for (const name of ["Light", "Dark", "High contrast", "System"]) {
      expect(within(themeSwitch).getByText(name)).toBeTruthy();
    }
  });

  it("frames the page with the Main navigation, the skip link and the theme switch in the rail", async () => {
    renderApp();
    await screen.findByRole("heading", { name: "Home" });
    const main = within(screen.getByRole("navigation", { name: "Main" }));
    expect(main.getByRole("link", { name: "Home" }).getAttribute("href")).toBe("/");
    expect(screen.getByRole("link", { name: "Upmo" }).getAttribute("href")).toBe("/");
    const skip = screen.getByRole("link", { name: "Skip to content" }).getAttribute("href") ?? "";
    expect(document.getElementById(skip.slice(1))).toBe(screen.getByRole("main"));
    expect(screen.getByRole("button", { name: "Collapse navigation" })).toBeTruthy();
    expect(main.queryByTestId("theme-switch")).toBeNull();
    expect(screen.getByTestId("theme-switch").closest(".upmo-app-frame__rail")).toBeTruthy();
  });

  it("provides upmoTheme", () => {
    function Probe() {
      const theme = useMantineTheme();
      return (
        <pre data-testid="theme-probe">
          {JSON.stringify({
            primaryColor: theme.primaryColor,
            fontFamily: theme.fontFamily,
            fontFamilyMonospace: theme.fontFamilyMonospace,
            primaryShade: theme.primaryShade,
            defaultRadius: theme.defaultRadius,
            white: theme.white,
            black: theme.black,
            emerald: theme.colors.emerald,
          })}
        </pre>
      );
    }
    render(
      <AppProviders>
        <Probe />
      </AppProviders>,
    );
    expect(JSON.parse(screen.getByTestId("theme-probe").textContent ?? "")).toEqual({
      primaryColor: upmoTheme.primaryColor,
      fontFamily: upmoTheme.fontFamily,
      fontFamilyMonospace: upmoTheme.fontFamilyMonospace,
      primaryShade: upmoTheme.primaryShade,
      defaultRadius: upmoTheme.defaultRadius,
      white: upmoTheme.white,
      black: upmoTheme.black,
      emerald: upmoTheme.colors?.emerald,
    });
  });

  it("sets the dark theme and stores the choice", async () => {
    renderApp();
    await screen.findByTestId("theme-switch");
    choose("Dark");
    expect(document.documentElement.getAttribute("data-theme")).toBe("dark");
    expect(screen.getByTestId("color-scheme").textContent).toBe("dark");
    expect(localStorage.getItem(themeStorageKey)).toBe("dark");
    expect(Object.keys(localStorage)).toEqual([themeStorageKey]);
  });

  it("sets the light theme", async () => {
    renderApp();
    await screen.findByTestId("theme-switch");
    choose("Dark");
    choose("Light");
    expect(document.documentElement.getAttribute("data-theme")).toBe("light");
    expect(screen.getByTestId("color-scheme").textContent).toBe("light");
  });

  it("sets the high contrast theme on a light Mantine scheme", async () => {
    renderApp();
    await screen.findByTestId("theme-switch");
    choose("High contrast");
    expect(document.documentElement.getAttribute("data-theme")).toBe("hc");
    expect(screen.getByTestId("color-scheme").textContent).toBe("light");
    expect(localStorage.getItem(themeStorageKey)).toBe("hc");
  });

  it("follows the OS when System is chosen", async () => {
    prefer("prefers-color-scheme: dark");
    renderApp();
    await screen.findByTestId("theme-switch");
    choose("Dark");
    choose("System");
    expect(document.documentElement.getAttribute("data-theme")).toBe("dark");
    expect(localStorage.getItem(themeStorageKey)).toBe("system");
    expect(Object.keys(localStorage)).toEqual([themeStorageKey]);
  });

  it("picks high contrast for System when the OS asks for more contrast", async () => {
    prefer("prefers-color-scheme: dark", "prefers-contrast: more");
    renderApp();
    await screen.findByTestId("theme-switch");
    expect(document.documentElement.getAttribute("data-theme")).toBe("hc");
  });

  it("restores a stored choice", async () => {
    localStorage.setItem(themeStorageKey, "hc");
    renderApp();
    const themeSwitch = await screen.findByTestId("theme-switch");
    expect(document.documentElement.getAttribute("data-theme")).toBe("hc");
    expect((within(themeSwitch).getByRole("radio", { name: "High contrast" }) as HTMLInputElement).checked).toBe(true);
  });

  it("falls back to System when the stored value is unknown", async () => {
    localStorage.setItem(themeStorageKey, "auto");
    renderApp();
    const themeSwitch = await screen.findByTestId("theme-switch");
    expect((within(themeSwitch).getByRole("radio", { name: "System" }) as HTMLInputElement).checked).toBe(true);
  });
});

describe("UPM-531 query retries", () => {
  it.each([
    ["a network error", new TypeError("Failed to fetch")],
    ["a 500", new BrainError(500, "internal")],
    ["a 503", new BrainError(503, "unavailable")],
    ["a network error the client wrapped", new BrainError(0, "unavailable")],
  ])("retries %s twice, then stops", (_name, error) => {
    expect([0, 1, 2].map((count) => shouldRetryQuery(count, error))).toEqual([true, true, false]);
  });

  it.each([400, 401, 403, 404, 409, 429])("never retries a %i", (status) => {
    expect(shouldRetryQuery(0, new BrainError(status, "refused"))).toBe(false);
  });

  it("never retries an aborted read", () => {
    expect(shouldRetryQuery(0, new DOMException("The read was stopped.", "AbortError"))).toBe(false);
    expect(shouldRetryQuery(0, Object.assign(new Error("stopped"), { name: "AbortError" }))).toBe(false);
  });
});

/** A brain that lists one task, with the reads every shell makes: ada as Owner, and the workspace name. */
function brain() {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input) => {
      const path = String(input);
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      if (path === "/api/tasks") {
        return Response.json([
          {
            id: "01990000-0000-7000-8000-000000000001",
            title: "Reconcile the accounts",
            status: "Working",
            phase: "Working",
            spent_micro_usd: 0,
            budget_micro_usd: 0,
            updated_at: "2026-11-08T09:00:00Z",
          },
        ]);
      }
      if (path === "/api/approvals" || path.startsWith("/api/notifications")) return Response.json([]);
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
      return Response.json({ error: "not found" }, { status: 404 });
    }),
  );
}

function renderTasks() {
  render(
    <AppProviders>
      <App history={createMemoryHistory({ initialEntries: ["/tasks"] })} />
    </AppProviders>,
  );
}

describe("UPM-390 the app without a client", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("reads the brain and shows no sample task", async () => {
    brain();
    renderTasks();

    expect(await screen.findByText("Reconcile the accounts")).toBeTruthy();
    expect(screen.getByTestId("task-count").textContent).toBe("1 task");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
  });

  it("shows the server error, not sample data, when no brain answers", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async () => {
        throw new TypeError("Failed to fetch");
      }),
    );
    renderTasks();

    expect((await screen.findByRole("alert")).textContent).toBe("Upmo can't reach the server.Try again");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
  });
});
