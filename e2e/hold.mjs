import { createRequire } from "node:module";
import { signInWithPassword } from "./session.mjs";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}

// e2e/seed-gateway.sql routes e2e-hold to fake-hold. With UPMO_FAKE_HOLD_SCRIPT
// set by e2e/web.override.yml, it says a few words, then asks to open a task,
// and answers a tool result with its text.
const route = "e2e-hold";
const said = "fake-hold says: checking before I open a task.";
const action = 'change open_task (goal="Plan the e2e hold")';
const preview = 'change open_task(goal="Plan the e2e hold")';
const allowLabel = "Also allow these actions for this chat";
const opened = 'tool_result: {"id":"';
const decisionPath = /^\/api\/chats\/([^/]+)\/holds\/([^/]+)\/(approve|deny)$/;

// A message in the shell's message area; an earlier toast with the same text may still be there.
async function toast(on, text) {
  await on.locator(".upmo-toaster").getByText(text, { exact: true }).first().waitFor();
}

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});

let page;
try {
  // No saved state: a fresh password sign-in, so an earlier check's step-up on
  // the shared session cannot make the first approve pass at once.
  const context = await browser.newContext({
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  page = await context.newPage();

  // Every hold decision and passkey step-up finish, in the order they answered.
  const answers = [];
  page.on("response", (response) => {
    const request = response.request();
    const path = new URL(response.url()).pathname;
    const decision = decisionPath.exec(path);
    if (request.method() !== "POST") return;
    if (decision) {
      answers.push({
        kind: decision[3],
        chat: decision[1],
        hold: decision[2],
        path,
        postData: request.postData(),
        status: response.status(),
        body: response.text().catch(() => ""),
      });
    } else if (path === "/api/passkeys/step-up/finish") {
      answers.push({ kind: "step-up", path, status: response.status() });
    }
  });
  const decisions = (kind) => answers.filter((answer) => answer.kind === kind);
  // A passkey account keeps the passkey path: no password dialog and no password verify.
  let passwordVerifies = 0;
  page.on("request", (request) => {
    if (request.method() === "POST" && new URL(request.url()).pathname === "/api/session/verify/password") passwordVerifies += 1;
  });

  await signInWithPassword(page, url);

  const log = page.getByRole("log", { name: "Messages" });
  const pill = page.getByRole("button", { name: /Agent, route and model:/ });
  const card = log.getByRole("group", { name: action, exact: true });
  const allow = card.getByRole("checkbox", { name: allowLabel, exact: true });
  const openedCount = () => log.evaluate((el, text) => el.innerText.split(text).length - 1, opened);

  async function write(text) {
    const draft = page.getByRole("textbox", { name: "Message" });
    await draft.fill(text);
    await draft.press("Enter");
  }

  // 1. A new chat on the hold route; the Agent stays Auto.
  await page.goto(new URL("/chat", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Chat" }).waitFor();
  await page.getByRole("heading", { level: 2 }).first().waitFor();
  await page.getByRole("navigation", { name: "Chat list" }).getByRole("button", { name: "New chat", exact: true }).click();
  await page.getByRole("heading", { level: 2, name: "New chat" }).waitFor();
  for (const [group, option] of [
    ["Agent", "Auto"],
    ["Model or route", route],
  ]) {
    if ((await pill.getAttribute("aria-expanded")) !== "true") {
      await pill.click();
    }
    await page.getByRole("menuitem", { name: group, exact: true }).hover();
    await page.getByRole("menuitemradio", { name: option, exact: true }).click();
  }
  if ((await pill.getAttribute("aria-expanded")) === "true") {
    await page.keyboard.press("Escape");
  }

  // 2. The reply starts streaming before it asks.
  const sentAt = Date.now();
  await write("Open a task for the hold check");
  await log.getByText(/fake-hold says:/).first().waitFor({ timeout: 15_000 });
  if ((await card.count()) !== 0) {
    throw new Error("step 2: the hold card showed before the reply asked");
  }

  // 3. The hold event brings the card well before the 30 s poll would.
  await card.waitFor({ timeout: Math.max(1, 10_000 - (Date.now() - sentAt)) });
  await log.getByText(said).first().waitFor();
  if ((await log.getByText("Thinking", { exact: true }).count()) !== 0) {
    throw new Error("step 3: Thinking shows beside the hold card");
  }
  const shown = await card.locator(".chat-hold-preview").evaluate((el) => {
    const style = getComputedStyle(el);
    return { text: el.textContent, whiteSpace: style.whiteSpace, overflowWrap: style.overflowWrap };
  });
  if (shown.text !== preview || shown.whiteSpace !== "pre-wrap" || shown.overflowWrap !== "anywhere") {
    throw new Error(`step 3: the preview is ${JSON.stringify(shown)}`);
  }
  await allow.waitFor();
  if (await allow.isChecked()) {
    throw new Error("step 3: allow for this chat starts ticked");
  }
  await page.waitForFunction(
    (text) =>
      [...document.querySelectorAll('[aria-live="polite"]')].some(
        (el) => !el.closest('[role="log"]') && el.textContent === text,
      ),
    `Approval needed: ${action}`,
    { timeout: 5_000 },
  );
  await page.getByText("Approve or deny first", { exact: true }).waitFor();
  await page.getByRole("button", { name: "Stop", exact: true }).waitFor();

  // 4. Deny: one bodyless post, then the reply goes on with the refusal.
  const denied = page.waitForResponse(
    (response) => response.request().method() === "POST" && /\/deny$/.test(new URL(response.url()).pathname),
  );
  await card.getByRole("button", { name: "Deny", exact: true }).click();
  await denied;
  await toast(page, "Tool call denied.");
  await card.waitFor({ state: "detached" });
  await log.getByText(/tool_error: denied by user/).first().waitFor({ timeout: 15_000 });
  const denies = decisions("deny");
  if (denies.length !== 1 || denies[0].postData !== null || denies[0].status !== 202) {
    throw new Error(`step 4: deny posts ${JSON.stringify(denies.map(({ path, postData, status }) => ({ path, postData, status })))}`);
  }
  const chatId = denies[0].chat;
  const firstHold = denies[0].hold;
  const rows = log.locator(".chat-tool-row");
  async function checkRows(statuses) {
    await rows.nth(statuses.length - 1).waitFor({ timeout: 15_000 });
    const actual = await rows.locator(".chat-tool-status").allTextContents();
    if (actual.join(",") !== statuses.join(",") || (await rows.count()) !== statuses.length) {
      throw new Error(`tool statuses: ${actual}, expected ${statuses}`);
    }
    if ((await rows.getByText("Open", { exact: true }).count()) !== statuses.length ||
        (await log.textContent()).includes("awaiting approval")) {
      throw new Error("expected Open rows without a pending placeholder");
    }
  }
  await checkRows(["Blocked", "Error"]);
  await rows.first().getByText("Needed approval", { exact: true }).waitFor();

  // 5. Ask again: a new hold, its checkbox unticked; tick it and approve.
  await write("Open it after all");
  await card.waitFor({ timeout: 15_000 });
  if (await allow.isChecked()) {
    throw new Error("step 5: allow for this chat starts ticked on the new hold");
  }
  await allow.check();
  const approved = page.waitForResponse(
    (response) =>
      response.request().method() === "POST" && /\/approve$/.test(new URL(response.url()).pathname) && response.status() === 202,
    { timeout: 30_000 },
  );
  await card.getByRole("button", { name: "Approve", exact: true }).click();
  await approved;
  await toast(page, "Tool call approved.");

  // 6. The stale session: 403, the passkey, then the same approve again.
  const steps = answers.filter((answer) => answer.kind === "approve" || answer.kind === "step-up");
  const first = steps[0];
  const firstBody = first?.kind === "approve" ? await first.body : "";
  let firstError;
  try {
    firstError = JSON.parse(firstBody);
  } catch {
    firstError = firstBody;
  }
  const order = steps.map((step) => `${step.kind} ${step.status}`);
  if (
    steps.length !== 3 ||
    first.kind !== "approve" ||
    first.status !== 403 ||
    JSON.stringify(firstError) !== JSON.stringify({ error: "sign in again" }) ||
    steps[1].kind !== "step-up" ||
    steps[1].status < 200 ||
    steps[1].status > 299 ||
    steps[2].kind !== "approve" ||
    steps[2].status !== 202
  ) {
    throw new Error(`step 6: approve answered ${JSON.stringify(order)}, first body ${JSON.stringify(firstBody)}`);
  }
  for (const approve of [steps[0], steps[2]]) {
    if (approve.path !== steps[0].path || approve.postData !== '{"allow_for_chat":true}') {
      throw new Error(`step 6: approve went to ${approve.path} with ${JSON.stringify(approve.postData)}`);
    }
  }
  if (steps[0].chat !== chatId || steps[0].hold === firstHold) {
    throw new Error(`step 6: approve went to chat ${steps[0].chat} hold ${steps[0].hold}, the denied hold was ${firstHold}`);
  }

  if (passwordVerifies !== 0 || (await page.getByRole("dialog", { name: "Confirm your password" }).count()) !== 0) {
    throw new Error(`step 6: the approve asked for the password: ${passwordVerifies} verify request(s), want 0, and no dialog`);
  }

  // 7. The card goes and the task opens.
  await card.waitFor({ state: "detached" });
  await page.waitForFunction(
    ([text]) => (document.querySelector('[role="log"]')?.innerText ?? "").includes(text),
    [opened],
    { timeout: 15_000 },
  );

  // 8. The allowance lets the next open_task run with no card.
  await write("One more");
  await page.waitForFunction(
    ([text]) => (document.querySelector('[role="log"]')?.innerText ?? "").split(text).length - 1 >= 2,
    [opened],
    { timeout: 15_000 },
  );
  if ((await card.count()) !== 0) {
    throw new Error("step 8: a hold card showed for an allowed open_task");
  }
  if ((await openedCount()) < 2) {
    throw new Error("step 8: no second opened task in the log");
  }
  if (decisions("approve").length !== 2) {
    throw new Error(`step 8: ${decisions("approve").length} approve posts, want 2`);
  }

  // 9. Only real results follow the approval requests.
  await checkRows(["Blocked", "Error", "Blocked", "Done", "Done"]);
  console.log("hold: card, deny, passkey approve and allow for this chat ok");
} catch (err) {
  if (page) {
    const text = await page.locator("body").innerText().catch(() => "");
    console.error(text.slice(0, 2000));
  }
  throw err;
} finally {
  await browser.close();
}
