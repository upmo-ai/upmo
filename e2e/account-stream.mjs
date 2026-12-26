import { randomUUID } from "node:crypto";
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
const pageUrl = (path) => new URL(path, url).href;

// UPM-236: the account stream tells an open page which list changed, so a
// change shows well before the 15 s poll. Later flows read the seeded bell and
// task list, so the notice and the task made here are deleted again.
const noticeTitle = "Account stream check: a new notice";
const taskGoal = "Account stream check: a task from another tab";
const within = 5_000;

const ownerQuery = `SELECT person.id::text AS ada
FROM identity.users AS person
JOIN identity.roles AS role ON role.id = person.role_id
WHERE role.key = 'owner'`;

// The event tables refuse deletes, so this turns triggers off (superuser
// only), as e2e/seed-tasks.sql does for the seeded tasks.
const taskDelete = `
DELETE FROM tasks.automation_fires WHERE task_id = $1::uuid;
DELETE FROM tasks.run_events WHERE run_id IN (SELECT id FROM tasks.runs WHERE task_id = $1::uuid);
DELETE FROM tasks.runs WHERE task_id = $1::uuid;
DELETE FROM tasks.checks WHERE task_id = $1::uuid;
DELETE FROM tasks.chat_events WHERE task_id = $1::uuid;
DELETE FROM tasks.task_events WHERE task_id = $1::uuid;
DELETE FROM tasks.live_turns WHERE task_id = $1::uuid;
DELETE FROM tasks.approvals WHERE task_id = $1::uuid;
DELETE FROM notices.notifications WHERE task_id = $1::uuid;
DELETE FROM tasks.tasks WHERE id = $1::uuid;`;

async function newContext(browser, storageState = storagePath) {
  return browser.newContext({
    storageState,
    viewport: { width: 1280, height: 900 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
}

// The bell's unread count, from its badge, as e2e/bell.mjs reads it.
async function unread(page) {
  const bell = page.getByRole("button", { name: /^Notifications, \d+ unread$/ });
  await bell.waitFor();
  const count = Number((await bell.textContent())?.trim());
  if (!Number.isInteger(count) || count < 1) throw new Error("the bell shows no unread count");
  return count;
}

const db = new Client({ connectionString: "postgres://upmo:upmo@postgres:5432/upmo" });
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
let noticeId = "";
let taskId = "";
try {
  await db.connect();
  const ada = (await db.query(ownerQuery)).rows[0]?.ada;
  if (!ada) throw new Error("no e2e owner");

  const context = await newContext(browser);
  const page = await context.newPage();
  // The stream answers 200 once it is open; it never finishes.
  const opened = page.waitForResponse(
    (response) => new URL(response.url()).pathname === "/api/stream" && response.status() === 200,
    { timeout: 30_000 },
  );
  await page.goto(pageUrl("/"), { waitUntil: "domcontentloaded", timeout: 30_000 });
  const home = page.getByRole("heading", { level: 1, name: "Home" });
  await home.or(page.getByLabel("Email")).waitFor({ timeout: 30_000 });
  if (!(await home.isVisible())) {
    await signInWithPassword(page, url);
    await home.waitFor();
  }
  await opened;
  const before = await unread(page);

  // A notice for the person shows in the bell on Home within 5 s, no reload.
  noticeId = (
    await db.query(`INSERT INTO notices.notifications (user_id, kind, title) VALUES ($1::uuid, 'question', $2) RETURNING id::text`, [
      ada,
      noticeTitle,
    ])
  ).rows[0].id;
  await page.getByRole("button", { name: `Notifications, ${before + 1} unread` }).waitFor({ timeout: within });

  // A task opened through the API in another context shows on the open Tasks
  // page within 5 s, no reload.
  await page.getByRole("link", { name: "Tasks", exact: true }).first().click();
  await page.getByRole("heading", { level: 1, name: "Tasks" }).waitFor();
  // The same person, signed in the same way, in a second context.
  const other = await newContext(browser, await context.storageState());
  const made = await other.request.post(pageUrl("/api/tasks"), {
    headers: { "Idempotency-Key": randomUUID() },
    data: { goal: taskGoal },
  });
  if (made.status() !== 201) throw new Error(`opening the task answered ${made.status()}: ${await made.text()}`);
  taskId = (await made.json()).id;
  await page.getByText(taskGoal, { exact: true }).first().waitFor({ timeout: within });
  await other.close();
  await context.close();

  console.log("account stream check passed");
} finally {
  await browser.close();
  if (noticeId) await db.query("DELETE FROM notices.notifications WHERE id = $1::uuid", [noticeId]);
  if (taskId) {
    await db.query("BEGIN");
    try {
      await db.query("SET LOCAL session_replication_role = replica");
      for (const statement of taskDelete.split(";").map((part) => part.trim()).filter(Boolean)) {
        await db.query(statement, [taskId]);
      }
      await db.query("COMMIT");
    } catch (error) {
      await db.query("ROLLBACK");
      throw error;
    }
  }
  await db.end();
}
