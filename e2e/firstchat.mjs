import { readFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { signInWithPassword, storagePath } from "./session.mjs";

const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");
const { Client } = require("pg");

const url = process.env.WEB_URL;
if (!url) throw new Error("WEB_URL is not set");

const name = "e2e-first";
const [gatewaySeed, chatSeed] = await Promise.all(
  ["seed-gateway.sql", "seed-chats.sql"].map((file) => readFile(new URL(file, import.meta.url), "utf8")),
);
const gatewayDeletes = gatewaySeed.split("\nINSERT INTO ", 1)[0] + "\nCOMMIT;";
const chatDeletes = chatSeed.split("\nCOMMIT;", 1)[0] + "\nCOMMIT;";

const db = new Client({ connectionString: "postgres://upmo:upmo@postgres:5432/upmo" });
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
try {
  await db.connect();
  const context = await browser.newContext({
    storageState: storagePath,
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  await signInWithPassword(page, url);

  const pageUrl = (path) => new URL(path, url).href;
  const button = (text) => page.getByRole("button", { name: text, exact: true });
  const list = page.getByRole("navigation", { name: "Chat list" }).locator(".chat-list-scroll ul li button");
  const log = page.getByRole("log", { name: "Messages" });
  const firstMessage = "Can my first chat answer?";

  async function providers() {
    const response = await page.request.get(pageUrl("/api/providers"));
    if (!response.ok()) throw new Error(`listing providers answered ${response.status()}`);
    return response.json();
  }

  async function send(text) {
    await page.getByRole("textbox", { name: "Message" }).fill(text);
    await button("Send").click();
  }

  try {
    try {
      await db.query(chatDeletes + "\n" + gatewayDeletes);
    } catch (error) {
      await db.query("ROLLBACK");
      throw error;
    }
    const accounts = await providers();
    if (JSON.stringify(accounts) !== "[]") throw new Error("expected no providers before the first chat");
    const chatsLoaded = page.waitForResponse(
      (res) => res.request().method() === "GET" && new URL(res.url()).pathname === "/api/chats",
    );
    await page.goto(pageUrl("/chat"), { waitUntil: "domcontentloaded" });
    const chats = await chatsLoaded;
    if (!chats.ok()) throw new Error(`listing chats answered ${chats.status()}`);
    if (JSON.stringify(await chats.json()) !== "[]") throw new Error("expected no saved chats before the first message");
    await page.getByRole("navigation", { name: "Chat list" }).waitFor();
    await page.getByTestId("chat-setup-guide").waitFor();
    if ((await list.count()) !== 0) throw new Error("expected an empty chat list");

    await page.getByTestId("chat-setup-guide").getByRole("link", { name: "route", exact: true }).click();
    await page.waitForURL(pageUrl("/settings/models"));
    await page.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
    await page.goto(pageUrl("/chat"), { waitUntil: "domcontentloaded" });
    await page.getByTestId("chat-setup-guide").waitFor();

    await send(firstMessage);
    await list.first().waitFor();
    if ((await list.count()) !== 1) throw new Error("the first message should create one chat");
    await log.getByText("Tried  (no usable model yet: add a provider and enable a model).", { exact: true }).waitFor();

    await page.goto(pageUrl("/settings/providers"), { waitUntil: "domcontentloaded" });
    await page.getByRole("link", { name: "Add provider" }).first().click();
    await page.getByRole("heading", { level: 1, name: "Connect a provider" }).waitFor();
    await button("Test provider").click();
    await button("Continue").click();
    await page.getByLabel(/Provider display name/).fill(name);
    // The fake adapter probes without a key, but chat dispatch opens the saved one.
    await page.getByLabel(/^API Key/).fill("fixture-first-chat");
    await button("Continue").click();
    await page.getByText("Connection Verification").waitFor();
    await button("Test connection").click();
    await page.getByText("Connection verified").waitFor();
    await page.getByText(/^The provider listed \d+ models?\.$/).waitFor();
    await button("Continue").click();
    await page.getByText(/Models & Pricing for/).waitFor();
    await page.getByRole("checkbox", { name: "Select fake-ok" }).check({ force: true });
    await page.getByText("Selected (1):", { exact: true }).waitFor();
    await button("Connect provider").click();
    const card = page.locator('[data-testid^="provider-card-"]').filter({ hasText: name });
    await card.getByText("Connected", { exact: true }).waitFor();

    await page.goto(pageUrl("/chat"), { waitUntil: "domcontentloaded" });
    await log.getByText(firstMessage, { exact: true }).waitFor();
    const secondMessage = "Try again with the connected provider.";
    await send(secondMessage);
    await log.getByText(secondMessage, { exact: true }).waitFor();
    await log.and(page.locator('[aria-busy="false"]')).getByText(
      "fake-ok says: this reply is scripted so the browser checks can read it whole.",
      { exact: true },
    ).waitFor();
    if ((await list.count()) !== 1) throw new Error("the second message should stay in the first chat");
  } finally {
    try {
      const account = (await providers()).find((provider) => provider.name === name);
      if (account) {
        const deleted = await page.request.delete(pageUrl(`/api/providers/${account.id}`));
        if (!deleted.ok() && deleted.status() !== 404) throw new Error(`deleting ${name} answered ${deleted.status()}`);
      }
    } finally {
      await db.query(gatewaySeed);
      await db.query(chatSeed);
    }
  }
} finally {
  await Promise.all([browser.close(), db.end()]);
}
console.log("first chat check passed");
