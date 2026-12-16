import { createRequire } from "node:module";
import { signInWithPassword, storagePath } from "./session.mjs";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 and pg here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");
const { Client } = require("pg");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}

// The dev database of the compose stack, reached on the compose network.
const databaseUrl = "postgres://upmo:upmo@postgres:5432/upmo";

// The scripted workspace account of e2e/seed-gateway.sql. e2e-spare runs plain-2.
const accountId = "e2e00000-0000-7000-8000-00000000f001";

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});
const db = new Client({ connectionString: databaseUrl });
await db.connect();

let context;
try {
  context = await browser.newContext({
    storageState: storagePath,
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  await signInWithPassword(page, url);

  const strip = page.getByRole("list", { name: "Roles", exact: true });
  const chatLine = strip.getByRole("listitem").filter({ hasText: /^Chat: / });
  const picker = page.getByRole("combobox", { name: "Chat default", exact: true });

  async function openModels() {
    await page.goto(new URL("/settings/models", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
    await page.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
    await strip.waitFor();
  }

  async function expectPicked(label) {
    const deadline = Date.now() + 5000;
    for (;;) {
      const value = await picker.inputValue();
      if (value === label) return;
      if (Date.now() > deadline) throw new Error(`the chat default reads ${JSON.stringify(value)}, expected ${label}`);
      await new Promise((resolve) => setTimeout(resolve, 100));
    }
  }

  async function dbNow() {
    const { rows } = await db.query("SELECT now() AS at");
    return rows[0].at;
  }

  // The first ledger row of the reply after since: the model that went first.
  async function firstAttempt(since) {
    const deadline = Date.now() + 5000;
    for (;;) {
      const { rows } = await db.query(
        "SELECT model, provider_account_id::text AS account, link_position FROM gateway.ledger WHERE at >= $1 AND source = 'chat' ORDER BY at LIMIT 1",
        [since],
      );
      if (rows.length > 0 || Date.now() > deadline) return rows[0];
      await new Promise((resolve) => setTimeout(resolve, 100));
    }
  }

  // A blank chat with no agent, route or model picked, so the saved default decides.
  async function replyWithEmptyPicks(text, reply) {
    await page.goto(new URL("/chat", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
    await page.getByRole("heading", { level: 1, name: "Chat" }).waitFor();
    await page.getByRole("heading", { level: 2 }).first().waitFor();
    await page.getByRole("navigation", { name: "Chat list" }).getByRole("button", { name: "New chat", exact: true }).click();
    await page.getByRole("heading", { level: 2, name: "New chat" }).waitFor();
    const posted = page.waitForRequest(
      (request) => request.method() === "POST" && /^\/api\/chats\/[^/]+$/.test(new URL(request.url()).pathname),
    );
    const start = await dbNow();
    const draft = page.getByRole("textbox", { name: "Message" });
    await draft.fill(text);
    await draft.press("Enter");
    const body = (await posted).postDataJSON();
    if (body.agent_id || body.route || body.pin) {
      throw new Error(`the line went out with picks: ${JSON.stringify(body)}`);
    }
    const log = page.getByRole("log", { name: "Messages" });
    try {
      await log.getByText(reply).waitFor({ timeout: 15_000 });
    } catch (cause) {
      const { rows } = await db.query("SELECT route, model, link_position, failure_class FROM gateway.ledger WHERE at >= $1 ORDER BY at", [start]);
      throw new Error(`no reply ${reply}: the chat reads ${JSON.stringify(await log.innerText())}, the ledger ${JSON.stringify(rows)}`, { cause });
    }
    return firstAttempt(start);
  }

  // An admin finds the page in the sidebar.
  await page.getByRole("link", { name: "Models and routes", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();

  // The sample decisions are gone; the routes stay read only under Advanced.
  await page.getByRole("heading", { level: 2, name: "Advanced" }).waitFor();
  const routes = page.getByRole("table", { name: "Routes", exact: true });
  await routes.waitFor();
  await routes.getByRole("cell", { name: "agent-dispatch", exact: true }).waitFor();
  await routes.getByRole("button", { name: "Show 3 hops for chat", exact: true }).click();
  const hops = page.getByRole("table", { name: "Hops for chat", exact: true });
  await hops.getByRole("cell", { name: "claude-3-7-sonnet", exact: true }).waitFor();
  await routes.getByRole("button", { name: "Hide 3 hops for chat", exact: true }).click();
  await hops.waitFor({ state: "detached" });
  for (const name of ["Decision gates", "Decisions"]) {
    const count = await page.getByRole("table", { name, exact: true }).count();
    if (count !== 0) throw new Error(`the page still has ${count} ${name} tables`);
  }

  // Models: the live roles, read only except chat.
  await strip.getByText("Summarize: same as the reply", { exact: true }).waitFor();
  await strip.getByText(/^Memory extract: /).waitFor();
  await strip.getByText(/^Memory embed: /).waitFor();
  await expectPicked("Default (automatic)");

  // 1. A model saved from its row goes first on a reply with empty picks.
  const models = page.getByRole("table", { name: "Models", exact: true });
  await models.getByRole("button", { name: "Set fake-ok on e2e-house as default", exact: true }).click();
  await chatLine.getByText("Chat: fake-ok on e2e-house", { exact: true }).waitFor();
  await openModels();
  await expectPicked("fake-ok on e2e-house");
  const pinned = await replyWithEmptyPicks("Models check: the saved model answers", /^fake-ok says: /);
  if (pinned?.model !== "fake-ok" || pinned.account !== accountId || pinned.link_position !== 0) {
    throw new Error(`the first attempt was ${JSON.stringify(pinned)}, expected fake-ok at position 0`);
  }

  // 2. A route saved through the picker carries the next reply.
  await openModels();
  await picker.click();
  await page.getByRole("option", { name: "Route e2e-spare", exact: true }).click();
  await chatLine.getByText("Chat: route e2e-spare", { exact: true }).waitFor();
  await openModels();
  await expectPicked("Route e2e-spare");
  // A model with no script answers with the fake adapter's plain reply.
  const spare = await replyWithEmptyPicks("Models check: the saved route answers", /^\s*ok\s*$/);
  if (spare?.model !== "plain-2" || spare.account !== accountId || spare.link_position !== 1) {
    throw new Error(`the first attempt was ${JSON.stringify(spare)}, expected plain-2 at position 1`);
  }

  // 3. Clear goes back to automatic on the configured chat route.
  await openModels();
  await page.getByRole("button", { name: "Clear", exact: true }).click();
  await chatLine.getByText(/^Chat: Default \(automatic\), .*route chat$/).waitFor();
  await openModels();
  await expectPicked("Default (automatic)");
  await chatLine.getByText(/^Chat: Default \(automatic\), .*route chat$/).waitFor();

  // Narrow screens scroll the tables inside their own region, not the page.
  await page.setViewportSize({ width: 360, height: 800 });
  await page.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
  const seen = [];
  const overflowDeadline = Date.now() + 10_000;
  for (;;) {
    const delta = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    seen.push(delta);
    const [a, b, c] = seen.slice(-3);
    if (a === b && b === c) break;
    if (Date.now() > overflowDeadline) {
      throw new Error(`the sideways measure never settled; last readings: ${seen.join(", ")}`);
    }
    await page.waitForTimeout(50);
  }
  const widths = await page.evaluate(() => {
    const viewport = window.innerWidth;
    const client = document.documentElement.clientWidth;
    const scroll = document.documentElement.scrollWidth;
    if (scroll <= client && scroll <= viewport) return { ok: true, viewport, client, scroll };
    let worst = null;
    for (const el of document.body.querySelectorAll("*")) {
      const right = el.getBoundingClientRect().right;
      if (!worst || right > worst.right) {
        const text = (el.textContent ?? "").replace(/\s+/g, " ").trim().slice(0, 80);
        worst = { right: Math.round(right), tag: el.tagName, className: String(el.className), text };
      }
    }
    return { ok: false, viewport, client, scroll, worst };
  });
  if (!widths.ok) {
    throw new Error(`models page scrolls sideways: ${JSON.stringify(widths)}`);
  }
  await page.setViewportSize({ width: 1280, height: 800 });

  console.log("models check passed");
} finally {
  // Whatever happened, the person goes back to automatic chat for the next flows.
  if (context) {
    const cleared = await context.request.delete(new URL("/api/chat/default", url).href);
    if (cleared.status() !== 204) {
      await browser.close();
      await db.end();
      throw new Error(`clearing the chat default answered ${cleared.status()}`);
    }
  }
  await browser.close();
  await db.end();
}
