import { readFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { signInWithPassword, storagePath } from "./session.mjs";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");
const { Client } = require("pg");

const url = process.env.WEB_URL;
if (!url) throw new Error("WEB_URL is not set");

// An auto-run task on an empty database, made through the UI only: a Test
// provider with the fake-task model, an agent on it and the task. The gateway
// runs with UPMO_FAKE_HOLD_SCRIPT=1 (e2e/web.override.yml), so fake-task plans,
// works and verifies by tool calls. Nothing here reloads a page: the plan
// approval, the bell and the final state must arrive live.
const providerName = "e2e-autorun";
const agentName = "Auto runner";
const goal = "Run the live approval flow";
const planGroup = "Approve the plan: Execute the e2e plan";
// What fake-task writes while it plans (internal/gateway/adapters/fake).
const planText = "I am planning the e2e task.";

const [taskSeed, gatewaySeed, chatSeed] = await Promise.all(
  ["seed-tasks.sql", "seed-gateway.sql", "seed-chats.sql"].map((file) =>
    readFile(new URL(file, import.meta.url), "utf8"),
  ),
);
const gatewayDeletes = gatewaySeed.split("\nINSERT INTO ", 1)[0] + "\nCOMMIT;";
const chatDeletes = chatSeed.split("\nCOMMIT;", 1)[0] + "\nCOMMIT;";
// Exactly the pause at the top of seed-tasks.sql.
const pauseTaskRun = `BEGIN;
INSERT INTO platform.river_queue (name, paused_at) VALUES ('task_run', now())
ON CONFLICT (name) DO UPDATE SET paused_at = EXCLUDED.paused_at;
SELECT pg_notify('platform.river_control', '{"action":"pause","queue":"task_run"}');
COMMIT;`;
const resumeTaskRun = `BEGIN;
UPDATE platform.river_queue SET paused_at = NULL, updated_at = now() WHERE name = 'task_run';
SELECT pg_notify('platform.river_control', '{"action":"resume","queue":"task_run"}');
COMMIT;`;
const ownerQuery = `SELECT person.id::text AS ada
FROM identity.users AS person
JOIN identity.roles AS role ON role.id = person.role_id
WHERE role.key = 'owner'`;

// shortcut: seed-tasks.sql is psql-only (\gset, \o); upgrade when the seed loses its meta-commands or the image gains psql.
function plainTaskSeed(ada) {
  if (!/^[0-9a-f-]{36}$/.test(ada)) throw new Error(`unexpected owner id ${JSON.stringify(ada)}`);
  const sql = taskSeed
    .replace(/^SELECT person\.id::text AS ada\n[\s\S]*?\\gset\n/m, "")
    .replaceAll(":'ada'", `'${ada}'`)
    .split("\n")
    .filter((line) => !line.startsWith("\\o"))
    .join("\n");
  if (sql.includes(":'ada'") || sql.split("\n").some((line) => line.startsWith("\\"))) {
    throw new Error("seed-tasks.sql still holds a psql meta-command after the transform");
  }
  return sql;
}

// The delete part of the task seed: everything before its inserts.
function taskDeletes(seed) {
  const [deletes] = seed.split("\n-- Insert with every trigger on.", 1);
  if (deletes === seed) throw new Error("seed-tasks.sql has no insert marker");
  return deletes;
}

async function step(name, run) {
  try {
    await run();
  } catch (error) {
    console.error(`autorun cleanup: ${name} failed: ${error instanceof Error ? error.message : String(error)}`);
    return error;
  }
  return undefined;
}

const db = new Client({ connectionString: "postgres://upmo:upmo@postgres:5432/upmo" });
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
let ada = "";
try {
  await db.connect();
  ada = (await db.query(ownerQuery)).rows[0]?.ada ?? "";
  const plainSeed = plainTaskSeed(ada);

  const context = await browser.newContext({
    storageState: storagePath,
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  await signInWithPassword(page, url);
  const pageUrl = (path) => new URL(path, url).href;
  const button = (target, text) => target.getByRole("button", { name: text, exact: true });

  async function getJson(path) {
    const response = await page.request.get(pageUrl(path));
    if (!response.ok()) throw new Error(`GET ${path} answered ${response.status()}`);
    return response.json();
  }

  async function expectBell(target, count) {
    const name = count === 0 ? "Notifications" : `Notifications, ${count} unread`;
    const bell = target.getByRole("button", { name, exact: true });
    await bell.waitFor({ timeout: 30_000 });
    const text = (await bell.textContent())?.trim();
    const want = count === 0 ? "" : String(count);
    if (text !== want) throw new Error(`bell badge shows ${JSON.stringify(text)}, expected ${JSON.stringify(want)}`);
  }

  // The bell holds exactly one unread row, wantRow; it closes again after.
  async function expectOneRow(wantRow) {
    await expectBell(page, 1);
    await button(page, "Notifications, 1 unread").click();
    const bellDialog = page.getByRole("dialog", { name: /^Notifications/ });
    await bellDialog.waitFor();
    const rowTexts = (
      await bellDialog.getByRole("list", { name: "Notifications" }).getByRole("listitem").allInnerTexts()
    ).map((text) => text.replace(/\s+/g, " ").trim());
    if (JSON.stringify(rowTexts) !== JSON.stringify([wantRow])) {
      throw new Error(`bell rows ${JSON.stringify(rowTexts)}, expected ${JSON.stringify([wantRow])}`);
    }
    // Escape closes only once focus is inside the popover.
    await page.waitForFunction(() => document.activeElement?.closest("[role='dialog']") != null);
    await page.keyboard.press("Escape");
    await bellDialog.waitFor({ state: "hidden" });
  }

  async function headerStatus(want, timeout) {
    await page.waitForFunction(
      (expected) => (document.querySelector(".task-header .upmo-status-badge")?.innerText ?? "").trim() === expected,
      want,
      { timeout },
    );
  }

  try {
    // An empty database for this person, then the task runner on.
    try {
      await db.query(
        [
          taskDeletes(plainSeed),
          chatDeletes,
          gatewayDeletes,
          `DELETE FROM agents.agents WHERE owner_user_id = '${ada}'::uuid;`,
          resumeTaskRun,
        ].join("\n"),
      );
    } catch (error) {
      await db.query("ROLLBACK");
      throw error;
    }

    // 5.a: nothing to start from.
    if (JSON.stringify(await getJson("/api/providers")) !== "[]") throw new Error("expected no providers");
    if (JSON.stringify(await getJson("/api/agents")) !== "[]") throw new Error("expected no agents");
    await page.goto(pageUrl("/tasks"), { waitUntil: "domcontentloaded" });
    await page.getByRole("heading", { name: "Your first task" }).waitFor();
    await page.getByText("No tasks underway", { exact: true }).waitFor();
    await expectBell(page, 0);

    // 5.b: the Test provider with the fake-task model, typed in because the
    // wizard's probe never lists it.
    await page.goto(pageUrl("/settings/providers"), { waitUntil: "domcontentloaded" });
    await page.getByRole("link", { name: "Add provider" }).first().click();
    await page.getByRole("heading", { level: 1, name: "Connect a provider" }).waitFor();
    await button(page, "Test provider").click();
    await button(page, "Continue").click();
    await page.getByLabel(/Provider display name/).fill(providerName);
    await page.getByLabel(/^API Key/).fill("fixture-autorun");
    await button(page, "Continue").click();
    await page.getByText("Connection Verification").waitFor();
    await button(page, "Test connection").click();
    await page.getByText("Connection verified").waitFor();
    await button(page, "Continue").click();
    await page.getByText(/Models & Pricing for/).waitFor();
    await page.getByLabel(/Add Custom Model Identifier/).fill("fake-task");
    await button(page, "Add").click();
    await page.getByText("Selected (1):", { exact: true }).waitFor();
    await button(page, "Connect provider").click();
    const providerCard = page.locator('[data-testid^="provider-card-"]').filter({ hasText: providerName });
    await providerCard.getByText("Connected", { exact: true }).waitFor();

    // 5.c: an agent on that model.
    await page.goto(pageUrl("/agents"), { waitUntil: "domcontentloaded" });
    await page.getByRole("button", { name: "New agent" }).first().click();
    const agentDialog = page.getByRole("dialog", { name: "New agent" });
    await agentDialog.waitFor();
    await agentDialog.getByLabel(/^Name/).fill(agentName);
    await agentDialog.getByLabel("Model", { exact: true }).fill("fake-task");
    await page.getByRole("option", { name: "fake-task", exact: true }).click();
    await button(agentDialog, "Create agent").click();
    await agentDialog.waitFor({ state: "hidden" });
    const agentCard = page
      .locator('[data-testid^="agent-card-"]')
      .filter({ has: page.getByRole("heading", { name: agentName, exact: true }) });
    await agentCard.getByText("Model: fake / fake-task", { exact: true }).waitFor();
    if ((await agentCard.getByText("Inactive", { exact: true }).count()) !== 0) {
      throw new Error("the agent on fake-task is inactive");
    }

    // 5.d: the auto-run task, from the empty state's button.
    await page.goto(pageUrl("/tasks"), { waitUntil: "domcontentloaded" });
    await page.getByRole("heading", { name: "Your first task" }).waitFor();
    await page.getByRole("button", { name: "New task" }).click();
    const taskDialog = page.getByRole("dialog", { name: "New task" });
    await taskDialog.waitFor();
    const pickedAgent = taskDialog.getByLabel("Agent", { exact: true });
    await pickedAgent.waitFor();
    if ((await pickedAgent.inputValue()) !== agentName) {
      throw new Error(`the dialog picked ${JSON.stringify(await pickedAgent.inputValue())}, expected ${agentName}`);
    }
    await taskDialog.getByLabel("Goal").fill(goal);
    await button(taskDialog, "Create task").click();
    await page.waitForURL(/\/tasks\/[0-9a-f-]{36}$/);
    await page.getByRole("heading", { level: 1, name: goal }).waitFor();

    // 5.e: a second tab on the list, with its own request log.
    const second = await context.newPage();
    const secondAsks = [];
    second.on("request", (request) =>
      secondAsks.push({ method: request.method(), path: new URL(request.url()).pathname }),
    );
    const listAnswered = second.waitForResponse(
      (res) => res.request().method() === "GET" && new URL(res.url()).pathname === "/api/tasks",
    );
    await second.goto(pageUrl("/tasks"), { waitUntil: "domcontentloaded", timeout: 30_000 });
    await listAnswered;
    const secondRow = second.getByRole("list", { name: "Tasks" }).getByRole("link", { name: new RegExp(goal) });
    await secondRow.waitFor();

    // 5.f: the plan approval shows up live on the task page and in the bell.
    // River may take up to about a minute to see the resume if the notify is missed.
    await page.bringToFront();
    // 11.a: the planning text streams into the Agent block, then stays as the saved turn.
    await page.locator("[data-testid='task-agent'][aria-busy='true']").waitFor({ timeout: 90_000 });
    await page.waitForFunction(
      (want) => (document.querySelector("[data-testid='task-agent']")?.textContent ?? "").trim() === want,
      planText,
      { timeout: 30_000 },
    );
    const group = page.getByRole("group", { name: planGroup });
    await group.waitFor({ timeout: 90_000 });
    await headerStatus("Needs approval", 30_000);
    await expectOneRow(`Unread: ${goal} Needs your approval Review`);
    // 12.a: the plan and its checks show while the plan waits, none checked yet.
    const plan = page.getByRole("region", { name: "Plan" });
    await plan.getByRole("heading", { name: "Plan", exact: true }).waitFor({ timeout: 30_000 });
    await plan.getByText("0 of 2 checks passed", { exact: true }).waitFor({ timeout: 5_000 });
    await plan.getByText("Summary describes the completed work", { exact: true }).waitFor({ timeout: 5_000 });
    const notChecked = await plan.getByText("Not checked yet", { exact: true }).count();
    if (notChecked !== 2) throw new Error(`the plan shows "Not checked yet" ${notChecked} times, expected 2`);

    // 5.g and 5.h: approve, and the task runs to Done without a reload.
    await button(group, "Approve").click();
    await group.waitFor({ state: "detached", timeout: 30_000 });
    await headerStatus("Done", 30_000);
    await page.getByRole("tab", { name: "Result" }).click();
    const result = page.getByTestId("task-result");
    await page.waitForFunction(
      (el) => (el?.textContent ?? "").includes("Completed the e2e auto-run task"),
      await result.elementHandle(),
      { timeout: 30_000 },
    );
    // The finished task leaves one notice for its owner.
    await expectOneRow(`Unread: ${goal} Finished Dismiss`);
    if ((await page.getByText("Continue by calling submit_plan or task_done.").count()) !== 0) {
      throw new Error("the runner nudged the fake-task model, so a turn was spent on plain text");
    }
    // 11.a: the saved planning turn is an Activity entry.
    await page.getByRole("tab", { name: "Activity" }).click();
    // 12.a: the passed checks arrived with the Done status, without a reload.
    await plan.getByText("2 of 2 checks passed", { exact: true }).waitFor({ timeout: 30_000 });
    await page.getByText("All events", { exact: true }).click();
    await page.getByRole("region", { name: "Activity" }).getByText(`Agent: ${planText}`).waitFor({ timeout: 5_000 });

    // 5.i: the second tab catches up when it comes back into view.
    secondAsks.length = 0;
    await second.bringToFront();
    await second.evaluate(() => document.dispatchEvent(new Event("visibilitychange", { bubbles: true })));
    const deadline = Date.now() + 5_000;
    while (!secondAsks.some((ask) => ask.method === "GET" && ask.path === "/api/tasks")) {
      if (Date.now() > deadline) throw new Error("the second tab did not read the list on focus");
      await second.waitForTimeout(100);
    }
    await second.waitForFunction(
      (title) =>
        [...document.querySelectorAll(".task-tile")].some(
          (tile) =>
            tile.querySelector(".task-tile-title")?.textContent === title &&
            tile.querySelector("[data-testid='task-status']")?.textContent === "Done",
        ),
      goal,
      { timeout: 5_000 },
    );
    await second.getByText("No tasks underway", { exact: true }).waitFor({ timeout: 5_000 });
  } finally {
    // Each step on its own, so one failure does not skip the rest. The runner
    // is paused first, so flows.mjs never finds it running.
    const failures = [
      await step("pause task_run", () => db.query(pauseTaskRun)),
      await step("delete the provider", async () => {
        const account = (await getJson("/api/providers")).find((provider) => provider.name === providerName);
        if (!account) return;
        const deleted = await page.request.delete(pageUrl(`/api/providers/${account.id}`));
        if (!deleted.ok() && deleted.status() !== 404) {
          throw new Error(`deleting ${providerName} answered ${deleted.status()}`);
        }
      }),
      await step("seed the tasks", () => db.query(plainSeed)),
      await step("delete the agents", () => db.query(`DELETE FROM agents.agents WHERE owner_user_id = '${ada}'::uuid`)),
      await step("seed the gateway and chats", async () => {
        await db.query(gatewaySeed);
        await db.query(chatSeed);
      }),
    ].filter((failure) => failure !== undefined);
    if (failures.length > 0) throw failures[0];
  }
} finally {
  await Promise.all([browser.close(), db.end()]);
}
console.log("autorun check passed");
