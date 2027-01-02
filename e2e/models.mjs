import { createRequire } from "node:module";
import { memberPage } from "./member.mjs";
import { bootstrapEmail, signInWithPassword, storagePath } from "./session.mjs";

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

// A message in the shell's message area; an earlier toast with the same text may still be there.
async function toast(on, text) {
  await on.locator(".upmo-toaster").getByText(text, { exact: true }).first().waitFor();
}

// The routes and accounts these checks make; removed at the end, and before they are made again.
const orderName = "e2e-order";
const madeName = "e2e-made";
const hiddenName = "e2e-hidden";
// Two accounts Ada shares with everyone; the second one goes private under the member's route.
const shareNames = ["e2e-route-one", "e2e-route-two"];
const shareIds = [];
// A person without settings:manage, invited by the owner through the live API.
const memberEmail = "riley.routes@example.com";
const memberName = "Riley Routes";
let orderRouteId;
let madeRouteId;
let hiddenRouteId;
let memberContext;
let member;
let context;

async function dropRoute(id, request) {
  const gone = await (request ?? context.request).delete(new URL(`/api/gateway/routes/${id}`, url).href);
  if (gone.status() !== 204 && gone.status() !== 404) throw new Error(`deleting route ${id} answered ${gone.status()}`);
}

async function dropShareAccounts() {
  await db.query("DELETE FROM gateway.provider_models WHERE account_id IN (SELECT id FROM gateway.provider_accounts WHERE name = ANY($1))", [shareNames]);
  await db.query("DELETE FROM gateway.provider_accounts WHERE name = ANY($1)", [shareNames]);
}

async function seedEmbeddingCatalog() {
  await db.query(
    `UPDATE gateway.provider_accounts SET pricing_provider = 'openai' WHERE id = $1`,
    [accountId],
  );
  await db.query(
    `INSERT INTO gateway.prices (vendor, model, version, kind, inputs, outputs, context_window, lifecycle)
     VALUES ('openai', 'text-embedding-3-small', '2026-12-27', 'embedding', '{text}', '{text}', 8192, 'active')
     ON CONFLICT (vendor, model) DO UPDATE SET kind = 'embedding', lifecycle = 'active', context_window = 8192`,
  );
  await db.query(
    `INSERT INTO gateway.provider_models (account_id, model, position)
     VALUES ($1, 'text-embedding-3-small', 8)
     ON CONFLICT (account_id, model) DO NOTHING`,
    [accountId],
  );
}

async function dropEmbeddingCatalog() {
  await db.query("DELETE FROM gateway.embedding_reindex WHERE account_id = $1", [accountId]).catch(() => {});
  await db.query("DELETE FROM gateway.provider_models WHERE account_id = $1 AND model = 'text-embedding-3-small'", [accountId]);
  await db.query("DELETE FROM gateway.prices WHERE vendor = 'openai' AND model = 'text-embedding-3-small'");
  await db.query("UPDATE gateway.provider_accounts SET pricing_provider = '' WHERE id = $1", [accountId]);
}

try {
  await seedEmbeddingCatalog();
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

  // UPM-370: catalog rows show the effective price rather than treating a NULL rate as zero.
  const catalogModels = page.getByRole("table", { name: "Catalog models", exact: true });
  await catalogModels.waitFor();
  await catalogModels.getByText("fake-ok", { exact: true }).waitFor();
  await catalogModels.getByText("Unknown", { exact: true }).first().waitFor();
  if ((await catalogModels.getByText("$0.00", { exact: true }).count()) !== 0) {
    throw new Error("a catalog model with no price rendered as $0.00");
  }
  const catalogSearch = page.getByRole("textbox", { name: "Search models", exact: true });
  await catalogSearch.fill("fake-ok");
  await catalogModels.getByText("fake-ok", { exact: true }).waitFor();
  await catalogSearch.fill("");

  // An administrator estimates and confirms an embedding change; the page reports an active reindex.
  const embeddings = page.getByRole("region", { name: "Embeddings", exact: true });
  await embeddings.waitFor();
  await embeddings.getByRole("combobox", { name: "Embedding model", exact: true }).click();
  await page.getByRole("option", { name: /text-embedding/i }).first().click();
  await embeddings.getByText(/Estimated cost/).waitFor();
  await embeddings.getByText(/Receiving provider/).waitFor();
  await embeddings.getByRole("button", { name: "Change embedding model", exact: true }).click();
  const embeddingConfirm = page.getByRole("dialog", { name: /Change embedding model/ });
  await embeddingConfirm.getByText(/Document size/).waitFor();
  await embeddingConfirm.getByRole("button", { name: "Confirm", exact: true }).click();
  await embeddings.getByText(/Reindexing/).waitFor();
  // The worker only writes a running row, so failing it here holds whatever it did first.
  await db.query(
    "UPDATE gateway.embedding_reindex SET state = 'failed', error = 'e2e stopped this change.', finished_at = now() WHERE account_id = $1",
    [accountId],
  );
  await openModels();
  await embeddings.getByText("text-embedding-3-small: e2e stopped this change.", { exact: true }).waitFor();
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
  // The shell's message area (the design system 2.4.0 Toaster) says the save happened.
  await toast(page, "Chat default saved.");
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

  // 12. Edit a route: move step 2 up and save; the new order holds after a reload.
  const routesUrl = new URL("/api/gateway/routes", url).href;
  // A route left by a stopped run goes first, so the name is free.
  for (const left of await (await context.request.get(routesUrl)).json()) {
    if (left.name === orderName) await dropRoute(left.id);
  }
  const made = await context.request.post(routesUrl, {
    data: {
      name: orderName,
      capability: "chat",
      decision: "",
      hops: [
        { account_id: accountId, model: "plain-1", position: 1 },
        { account_id: accountId, model: "plain-2", position: 2 },
      ],
    },
  });
  if (made.status() !== 201) throw new Error(`creating ${orderName} answered ${made.status()}: ${await made.text()}`);
  orderRouteId = (await made.json()).id;

  async function storedOrder() {
    const { rows } = await db.query("SELECT model FROM gateway.route_links WHERE route_id = $1 ORDER BY position", [orderRouteId]);
    return rows.map((row) => row.model).join(",");
  }

  async function shownOrder(name = orderName) {
    await openModels();
    await routes.getByRole("button", { name: `Show 2 hops for ${name}`, exact: true }).click();
    const table = page.getByRole("table", { name: `Hops for ${name}`, exact: true });
    await table.waitFor();
    return (await table.locator("tbody tr").evaluateAll((rows) => rows.map((row) => row.cells[2]?.textContent))).join(",");
  }

  // One step row of the form: Add step, then pick the model it names.
  async function addStep(on, step, label) {
    await on.getByRole("button", { name: "Add step", exact: true }).click();
    await on.getByRole("combobox", { name: `Step ${step}`, exact: true }).click();
    await on.getByRole("option", { name: label, exact: true }).click();
  }

  if ((await shownOrder()) !== "plain-1,plain-2") throw new Error(`${orderName} did not start as plain-1, plain-2`);
  await routes.getByRole("link", { name: `Edit ${orderName}`, exact: true }).click();
  await page.getByRole("heading", { level: 1, name: `Edit route ${orderName}` }).waitFor();
  const steps = page.getByRole("list", { name: "Steps", exact: true });
  await steps.getByRole("button", { name: "Move step 2 up", exact: true }).click();
  const patched = page.waitForRequest(
    (request) => request.method() === "PATCH" && new URL(request.url()).pathname === `/api/gateway/routes/${orderRouteId}`,
  );
  await page.getByRole("button", { name: "Save", exact: true }).click();
  const sent = (await patched).postDataJSON();
  const keys = Object.keys(sent).sort().join(",");
  const hopKeys = sent.hops.map((hop) => Object.keys(hop).sort().join("+")).join(",");
  const positions = sent.hops.map((hop) => hop.position).join(",");
  if (keys !== "hops,name" || hopKeys !== "link_id+position,link_id+position" || positions !== "1,2") {
    throw new Error(`the save sent ${JSON.stringify(sent)}`);
  }
  await toast(page, "Route saved.");
  if ((await storedOrder()) !== "plain-2,plain-1") throw new Error(`the stored order is ${await storedOrder()}`);
  await page.reload({ waitUntil: "domcontentloaded" });
  await page.getByRole("heading", { level: 1, name: `Edit route ${orderName}` }).waitFor();
  const first = page.getByRole("combobox", { name: "Step 1", exact: true });
  await first.waitFor();
  const firstValueDeadline = Date.now() + 5000;
  while ((await first.inputValue()) !== "plain-2 on e2e-house") {
    if (Date.now() > firstValueDeadline) throw new Error(`step 1 reads ${JSON.stringify(await first.inputValue())} after a reload`);
    await page.waitForTimeout(100);
  }
  const after = await shownOrder();
  if (after !== "plain-2,plain-1") throw new Error(`after a reload the table shows ${after}`);
  await dropRoute(orderRouteId);
  orderRouteId = undefined;

  // 11. A route made on the page, with two steps, is listed with both and reads as yours.
  for (const left of await (await context.request.get(routesUrl)).json()) {
    if (left.name === madeName) await dropRoute(left.id);
  }
  await openModels();
  await page.getByRole("link", { name: "New route", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "New route" }).waitFor();
  await page.getByRole("textbox", { name: "Name", exact: true }).fill(madeName);
  await addStep(page, 1, "plain-1 on e2e-house");
  await addStep(page, 2, "fake-ok on e2e-house");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
  madeRouteId = (await (await context.request.get(routesUrl)).json()).find((route) => route.name === madeName)?.id;
  if (!madeRouteId) throw new Error(`${madeName} is not in GET /api/gateway/routes after a save`);
  await routes.getByRole("row").filter({ hasText: madeName }).getByText("Yours", { exact: true }).waitFor();
  const madeSteps = await shownOrder(madeName);
  if (madeSteps !== "plain-1,fake-ok") throw new Error(`the new route shows ${madeSteps}`);

  // 14. Shared with everyone, then deleted from the table through its dialog.
  await routes.getByRole("link", { name: `Edit ${madeName}`, exact: true }).click();
  await page.getByRole("heading", { level: 1, name: `Edit route ${madeName}` }).waitFor();
  await page.getByRole("radio", { name: "Everyone", exact: true }).check();
  await page.getByRole("button", { name: "Save sharing", exact: true }).click();
  await toast(page, "Sharing saved.");
  const sharedRoute = (await (await context.request.get(routesUrl)).json()).find((route) => route.name === madeName);
  if (sharedRoute?.visibility !== "everyone") {
    throw new Error(`after Save sharing the route reads ${JSON.stringify(sharedRoute?.visibility)}`);
  }
  await openModels();
  await routes.getByRole("button", { name: `Delete ${madeName}`, exact: true }).click();
  const deleteDialog = page.getByRole("dialog", { name: `Delete route ${madeName}?` });
  await deleteDialog.getByText("Chat and agents that use it fall back to the automatic order.", { exact: true }).waitFor();
  await deleteDialog.getByRole("button", { name: "Delete route", exact: true }).click();
  await deleteDialog.waitFor({ state: "hidden" });
  await routes.getByRole("cell", { name: madeName, exact: true }).waitFor({ state: "detached" });
  if ((await (await context.request.get(routesUrl)).json()).some((route) => route.name === madeName)) {
    throw new Error(`${madeName} is still in the list after Delete`);
  }
  madeRouteId = undefined;

  // 13. A step whose account the person cannot see is kept when they save the route.
  ({ context: memberContext, page: member } = await memberPage(browser, page, memberEmail, memberName));
  // A route left by a stopped run goes first: it would hold on to the accounts below.
  for (const left of await (await member.request.get(routesUrl)).json()) {
    if (left.name.startsWith(hiddenName)) await dropRoute(left.id, member.request);
  }
  // Two accounts of Ada's, shared with everyone, written as e2e/seed-gateway.sql
  // writes its own: the providers API asks for a fresh passkey, which this
  // flow's person has no authenticator for.
  const people = await (await context.request.get(new URL("/api/members", url).href)).json();
  const ownerId = people.find((person) => person.email === bootstrapEmail)?.id;
  if (!ownerId) throw new Error(`${bootstrapEmail} is not in GET /api/members`);
  await dropShareAccounts();
  for (const [at, shareName] of shareNames.entries()) {
    const id = `e2e00000-0000-7000-8000-0000000000${at === 0 ? "11" : "12"}`;
    await db.query(
      "INSERT INTO gateway.provider_accounts (id, owner_user_id, name, adapter, credential_ref, plan_kind, house, visibility, provider, status) VALUES ($1, $2, $3, 'fake', $3, 'local', false, 'everyone', 'e2e', 'Connected')",
      [id, ownerId, shareName],
    );
    await db.query("INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1, $2, 1)", [
      id,
      at === 0 ? "fake-ok" : "fake-slow",
    ]);
    shareIds.push(id);
  }
  await member.goto(new URL("/settings/models", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await member.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
  await member.getByRole("link", { name: "New route", exact: true }).click();
  await member.getByRole("heading", { level: 1, name: "New route" }).waitFor();
  await member.getByRole("textbox", { name: "Name", exact: true }).fill(hiddenName);
  await addStep(member, 1, `fake-ok on ${shareNames[0]}`);
  await addStep(member, 2, `fake-slow on ${shareNames[1]}`);
  await member.getByRole("button", { name: "Save", exact: true }).click();
  await member.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
  hiddenRouteId = (await (await member.request.get(routesUrl)).json()).find((route) => route.name === hiddenName)?.id;
  if (!hiddenRouteId) throw new Error(`the member's ${hiddenName} is not in GET /api/gateway/routes`);

  // The second account goes private: the member keeps a route they can no longer read in full.
  await db.query("UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1", [shareIds[1]]);

  await member.goto(new URL(`/settings/models/routes/${hiddenRouteId}/edit`, url).href, {
    waitUntil: "domcontentloaded",
    timeout: 30_000,
  });
  await member.getByRole("heading", { level: 1, name: `Edit route ${hiddenName}` }).waitFor();
  await member.getByRole("list", { name: "Steps", exact: true }).getByText("Unavailable step", { exact: true }).waitFor();
  if ((await member.getByRole("combobox", { name: "Step 2", exact: true }).count()) !== 0) {
    throw new Error("the member is offered a picker for a step they cannot see");
  }
  await member.getByRole("textbox", { name: "Name", exact: true }).fill(`${hiddenName}-kept`);
  await member.getByRole("button", { name: "Save", exact: true }).click();
  await toast(member, "Route saved.");

  const kept = (await (await member.request.get(routesUrl)).json()).find((route) => route.id === hiddenRouteId);
  if (kept?.name !== `${hiddenName}-kept` || kept.hops.length !== 2) {
    throw new Error(`after the rename the member reads ${JSON.stringify(kept)}`);
  }
  const { rows: keptSteps } = await db.query(
    "SELECT provider_account_id::text AS account, model FROM gateway.route_links WHERE route_id = $1 ORDER BY position",
    [hiddenRouteId],
  );
  if (keptSteps.length !== 2 || keptSteps[1].account !== shareIds[1] || keptSteps[1].model !== "fake-slow") {
    throw new Error(`the stored steps are ${JSON.stringify(keptSteps)}`);
  }

  // The workspace turns member routes off: the member keeps the route but cannot add or delete one.
  const {
    rows: [{ allow_member_routes: routesBefore }],
  } = await db.query("SELECT allow_member_routes FROM identity.workspace WHERE id");
  try {
    await db.query("UPDATE identity.workspace SET allow_member_routes = false WHERE id");
    await member.goto(new URL("/settings/models", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
    await member.getByRole("heading", { level: 1, name: "Models and routes" }).waitFor();
    await member
      .getByRole("table", { name: "Routes" })
      .getByText("Turned off by your workspace", { exact: true })
      .waitFor();
    if ((await member.getByRole("link", { name: "New route", exact: true }).count()) !== 0) {
      throw new Error("the member is offered New route while member routes are off");
    }
    const refused = await member.request.delete(new URL(`/api/gateway/routes/${hiddenRouteId}`, url).href);
    if (refused.status() !== 403) {
      throw new Error(`deleting the member's route while member routes are off answered ${refused.status()}`);
    }
  } finally {
    await db.query("UPDATE identity.workspace SET allow_member_routes = $1 WHERE id", [routesBefore]);
  }

  await dropRoute(hiddenRouteId, member.request);
  hiddenRouteId = undefined;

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
  // Whatever happened, the routes and accounts these checks made go, and the
  // person goes back to automatic chat for the next flows. A route goes before
  // the account it uses: an account a route uses cannot be removed.
  if (member && hiddenRouteId) await dropRoute(hiddenRouteId, member.request).catch((cause) => console.error(cause));
  if (memberContext) await memberContext.close().catch((cause) => console.error(cause));
  if (context) {
    for (const id of [orderRouteId, madeRouteId]) {
      if (id) await dropRoute(id).catch((cause) => console.error(cause));
    }
  }
  if (shareIds.length > 0) await dropShareAccounts().catch((cause) => console.error(cause));
  await dropEmbeddingCatalog().catch((cause) => console.error(cause));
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
