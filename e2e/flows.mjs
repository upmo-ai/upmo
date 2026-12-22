import { randomUUID } from "node:crypto";
import { createRequire } from "node:module";
import { signInWithPassword, storagePath } from "./session.mjs";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}

const pendingResult = "The final result shows up here when the task is done.";

// The tasks e2e/seed-tasks.sql puts in the e2e person's list.
const titles = {
  mail: "Sort the morning mail",
  plan: "Plan the launch email",
  approval: "Email the supplier statements",
  deny: "Draft the renewal notice",
  failed: "Close the week for Kodeeo Limited",
  parent: "Close the books for October",
  done: "Reconcile the accounts",
  draft: "Draft the October summary",
  question: "Confirm the invoice currency",
};
const seeded = Object.keys(titles).length;

// The actions of the three seeded approvals; the card is named by its action.
const actions = {
  email: "Email the October supplier statements to ap@supplier.example",
  renewal: "Send the renewal notice to billing@registrar.example",
  question: "Which currency should the October invoices use?",
};

// The full question the seeded question approval shows, and the warning for a
// question that came from content the task read.
const questionPreview = `${actions.question}\nThe supplier quotes in EUR and USD.`;
const questionWarning = "This came from content the task read. Check it before you answer.";

function pageUrl(path) {
  return new URL(path, url).href;
}

async function settleText(locator, expected) {
  const deadline = Date.now() + 5000;
  let last = "";
  while (Date.now() < deadline) {
    last = (await locator.innerText()).trim();
    if (last === expected) return;
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  throw new Error(`text ${JSON.stringify(last)}, expected ${JSON.stringify(expected)}`);
}

function chooseFilter(page, name) {
  return page.getByTestId("task-filter").getByText(name, { exact: true }).click();
}

// The shell slides the sidebar away after a resize; measure once the tile
// has stopped moving.
async function settleBox(locator) {
  const deadline = Date.now() + 5000;
  let last = "";
  while (Date.now() < deadline) {
    const box = JSON.stringify(await locator.boundingBox());
    if (box === last) return;
    last = box;
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error(`box kept moving: ${last}`);
}

async function expectBadgesFullyVisible(page) {
  await page.setViewportSize({ width: 360, height: 800 });
  const badges = page.locator(".task-tile [data-testid='task-status']");
  await badges.first().waitFor();
  await settleBox(page.locator(".task-tile").first());
  const results = await badges.evaluateAll((nodes) =>
    nodes.map((el) => {
      const label = el.querySelector(".mantine-Badge-label") ?? el;
      const text = (label.textContent ?? "").replace(/\s+/g, " ").trim();
      const range = document.createRange();
      range.selectNodeContents(label);
      const textBox = range.getBoundingClientRect();
      const clips = (style, axis) => {
        const value = axis === "x" ? style.overflowX : style.overflowY;
        return value === "hidden" || value === "clip" || value === "scroll" || value === "auto";
      };
      let clipped = text.length === 0 || textBox.width < 1 || textBox.height < 1;
      let reason = clipped ? "empty" : "";
      let node = label;
      while (node && node instanceof Element) {
        const style = getComputedStyle(node);
        const box = node.getBoundingClientRect();
        if (
          clips(style, "x") &&
          (textBox.left < box.left - 1 || textBox.right > box.right + 1)
        ) {
          clipped = true;
          reason = "x";
        }
        if (
          clips(style, "y") &&
          (textBox.top < box.top - 1 || textBox.bottom > box.bottom + 1)
        ) {
          clipped = true;
          reason = "y";
        }
        if (node.classList.contains("task-tile")) break;
        node = node.parentElement;
      }
      return { text, clipped, reason };
    }),
  );
  const texts = results.map((result) => result.text);
  if (!texts.includes("Needs approval")) {
    throw new Error(`expected a Needs approval badge, saw ${texts.join(", ")}`);
  }
  const cut = results.filter((result) => result.clipped);
  if (cut.length > 0) {
    throw new Error(`task badge cut off: ${JSON.stringify(cut)}`);
  }
  await page.setViewportSize({ width: 1280, height: 800 });
}

async function signIn(page) {
  await signInWithPassword(page, url);
}

function headerStatus(page) {
  return page.locator(".task-header .upmo-status-badge");
}

// The phase rail drops its aria-current marker once the task is Done, so the
// badge and the marker are read together in one page evaluation. Reading them
// with separate locator calls can see the marker, lose it to the Done render,
// and then wait on a marker that never comes back.
//
// Resolves with the badge text and the current phase once the task is Done or
// its phase differs from `from` (null accepts any phase).
async function awaitPhase(page, from) {
  const seen = await page.waitForFunction(
    (before) => {
      const badge = document.querySelector(".task-header .upmo-status-badge");
      const marker = document.querySelector("[aria-current='step']");
      const status = (badge?.innerText ?? "").trim();
      const phase = (marker?.innerText ?? "").trim();
      if (status === "Done" || (phase !== "" && phase !== before)) return { status, phase };
      return null;
    },
    from,
    { timeout: 5000 },
  );
  return seen.jsonValue();
}

async function openTasks(page) {
  await page.getByRole("link", { name: "Tasks", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "Tasks" }).waitFor();
}

async function openTask(page, title) {
  await openTasks(page);
  await page.getByRole("link", { name: title }).click();
  await page.getByRole("heading", { level: 1, name: title }).waitFor();
}

async function expectNoPlaceholderText(page, what) {
  const body = await page.locator("body").innerText();
  if (/\bundefined\b|\bnull\b|NaN/.test(body)) {
    throw new Error(`${what} shows a missing value: ${body}`);
  }
}

// Read only: the list, its filters and what each seeded task shows. It runs in
// both themes, so it must leave the tasks as it found them. The approval card
// is read here; deciding the two approvals waits for approvalFlow, which runs
// after it. The preparing panel belongs to the runtime ticket and stays on
// sample data until then, so this flow does not cover it.
async function taskFlow(page, { checkBadges, theme }) {
  await signIn(page);
  if (theme) {
    await page.locator(`html[data-theme="${theme}"]`).waitFor();
  }
  await openTasks(page);
  await page.getByRole("link", { name: titles.mail }).waitFor();
  await settleText(page.getByTestId("task-count"), `${seeded} tasks`);
  if ((await page.getByRole("link", { name: "Daily finance digest", exact: true }).count()) !== 0) {
    throw new Error("the list shows a sample task");
  }
  if (checkBadges) await expectBadgesFullyVisible(page);

  await chooseFilter(page, "Underway");
  await settleText(page.getByTestId("task-count"), "4 tasks");
  for (const title of [titles.mail, titles.plan, titles.parent, titles.draft]) {
    await page.getByRole("link", { name: title }).waitFor();
  }
  for (const waiting of [titles.approval, titles.deny, titles.question]) {
    if ((await page.getByRole("link", { name: waiting }).count()) !== 0) {
      throw new Error("the Underway filter kept a task that needs approval");
    }
  }
  await chooseFilter(page, "Needs approval");
  await settleText(page.getByTestId("task-count"), "3 tasks");
  for (const waiting of [titles.approval, titles.deny, titles.question]) {
    await page.getByRole("link", { name: waiting }).waitFor();
  }
  await chooseFilter(page, "Done");
  await settleText(page.getByTestId("task-count"), "1 task");
  await page.getByRole("link", { name: titles.done }).waitFor();
  await chooseFilter(page, "Failed");
  await settleText(page.getByTestId("task-count"), "1 task");
  await page.getByRole("link", { name: titles.failed }).waitFor();
  await chooseFilter(page, "All");
  await settleText(page.getByTestId("task-count"), `${seeded} tasks`);

  // A task read by its own id: events, with the chat line among them.
  await page.getByRole("link", { name: titles.mail }).click();
  await page.getByRole("heading", { level: 1, name: titles.mail }).waitFor();
  await settleText(headerStatus(page), "Working");
  await page
    .getByRole("list", { name: "Messages" })
    .getByText("Read the support mailbox first.")
    .waitFor();
  await page.getByText("All events", { exact: true }).click();
  const activity = page.getByRole("region", { name: "Activity" });
  await activity.getByText("4 events").waitFor();
  const lines = (await activity.locator(".upmo-eventstream__msg").allInnerTexts()).map((line) => line.trim());
  const expected = ["Task opened", "Planning", "Moved on to Working", "You: Read the support mailbox first."];
  if (lines.join("|") !== expected.join("|")) {
    throw new Error(`events ${JSON.stringify(lines)}, expected ${JSON.stringify(expected)}`);
  }
  await page.getByRole("tab", { name: "Result" }).click();
  await settleText(page.getByTestId("task-result"), pendingResult);
  await expectNoPlaceholderText(page, "the Working task");

  // Waiting for approval: the card says what it wants, and nothing advances.
  await openTask(page, titles.approval);
  await settleText(headerStatus(page), "Needs approval");
  await page.getByRole("group", { name: actions.email }).waitFor();
  if (await page.getByRole("button", { name: "Next phase" }).isEnabled()) {
    throw new Error("next phase was enabled while waiting");
  }
  await expectNoPlaceholderText(page, "the Needs approval task");

  // Failed, with its cause.
  await openTask(page, titles.failed);
  await settleText(headerStatus(page), "Failed");
  if (await page.getByRole("button", { name: "Next phase" }).isEnabled()) {
    throw new Error("next phase was enabled on a failed task");
  }
  await expectNoPlaceholderText(page, "the Failed task");

  // A parent lists its two children with their own status.
  await openTask(page, titles.parent);
  const subtasks = page.getByRole("list", { name: "Subtasks" });
  await subtasks.waitFor();
  const rows = (await subtasks.locator("li").allInnerTexts()).map((row) => row.replace(/\s+/g, " ").trim());
  if (
    rows.length !== 2 ||
    !rows.some((row) => row.includes(titles.done) && row.includes("Done")) ||
    !rows.some((row) => row.includes(titles.draft) && row.includes("Working"))
  ) {
    throw new Error(`unexpected subtasks: ${JSON.stringify(rows)}`);
  }
  await expectNoPlaceholderText(page, "the parent task");

  // A subtask shows the line its parent sent, labeled as from the parent.
  await openTask(page, titles.draft);
  const fromParent = page.getByRole("list", { name: "Messages" }).locator("li", { hasText: "Use the October ledger." });
  await fromParent.waitFor();
  if (!(await fromParent.innerText()).includes("From the parent task")) {
    throw new Error("the parent line is not labeled as from the parent task");
  }

  // A finished subtask shows the result it stored.
  await openTask(page, titles.done);
  await settleText(headerStatus(page), "Done");
  await page.getByRole("tab", { name: "Result" }).click();
  const result = await page.getByTestId("task-result").innerText();
  for (const stored of ["The accounts reconcile.", "All 31 ledger entries matched the bank statement."]) {
    if (!result.includes(stored)) throw new Error(`result ${JSON.stringify(result)} misses ${stored}`);
  }
  await expectNoPlaceholderText(page, "the Done task");
}

// Changes the seeded tasks, so it runs once, after the read only flows. What it
// writes must survive a reload: that is the brain keeping it.
async function changeFlow(page) {
  await signIn(page);

  await openTask(page, titles.mail);
  await page.getByLabel("Message this task").fill("Skip the drafts folder");
  await page.getByRole("button", { name: "Send message" }).click();
  const messages = page.getByRole("list", { name: "Messages" });
  await messages.getByText("Skip the drafts folder").waitFor();
  await page.waitForFunction(
    () => document.querySelector("textarea[aria-label='Message this task']")?.value === "",
  );
  await page.reload();
  await page.getByRole("heading", { level: 1, name: titles.mail }).waitFor();
  await messages.getByText("Read the support mailbox first.").waitFor();
  await messages.getByText("Skip the drafts folder").waitFor();

  // Next phase on a Planning task moves it to Working, and the brain keeps it.
  await openTask(page, titles.plan);
  await settleText(headerStatus(page), "Planning");
  await page.getByRole("button", { name: "Next phase" }).click();
  const seen = await awaitPhase(page, "Planning");
  if (seen.phase !== "Working" || seen.status !== "Working") {
    throw new Error(`advance showed ${JSON.stringify(seen)}, expected Working`);
  }
  await page.reload();
  await page.getByRole("heading", { level: 1, name: titles.plan }).waitFor();
  await settleText(headerStatus(page), "Working");
  await page.getByText("All events", { exact: true }).click();
  const advanced = page.getByRole("region", { name: "Activity" }).locator(".upmo-eventstream__msg");
  await advanced.last().waitFor();
  const last = (await advanced.last().innerText()).trim();
  if (last !== "Moved on to Working") throw new Error(`last event is ${JSON.stringify(last)}`);

  // The list and its filters follow what the brain now holds.
  await openTasks(page);
  await settleText(page.getByTestId("task-count"), `${seeded} tasks`);
  await chooseFilter(page, "Underway");
  await settleText(page.getByTestId("task-count"), "4 tasks");
}

// Decides the three seeded approvals. An approval resumes its task, a denial
// resumes the other and leaves a chat line for the agent, and an answer returns
// the question's task to Working; each must survive a
// reload, which is the brain keeping them. It runs after the read only flows,
// because nothing waits on these tasks afterwards.
async function approvalFlow(page) {
  await signIn(page);

  await openTask(page, titles.approval);
  await settleText(headerStatus(page), "Needs approval");
  const email = page.getByRole("group", { name: actions.email });
  await email.waitFor();
  await email.getByRole("button", { name: "Approve" }).click();
  await settleText(headerStatus(page), "Working");
  await email.waitFor({ state: "detached" });

  await page.reload();
  await page.getByRole("heading", { level: 1, name: titles.approval }).waitFor();
  await settleText(headerStatus(page), "Working");
  await page.getByRole("group", { name: actions.email }).waitFor({ state: "detached" });
  await page.getByText("All events", { exact: true }).click();
  const approved = page.getByRole("region", { name: "Activity" }).locator(".upmo-eventstream__msg");
  await approved.last().waitFor();
  await settleText(approved.last(), "Approval given");

  await openTask(page, titles.deny);
  await settleText(headerStatus(page), "Needs approval");
  const renewal = page.getByRole("group", { name: actions.renewal });
  await renewal.waitFor();
  await renewal.getByRole("button", { name: "Deny" }).click();
  await settleText(headerStatus(page), "Working");
  await renewal.waitFor({ state: "detached" });

  await page.reload();
  await page.getByRole("heading", { level: 1, name: titles.deny }).waitFor();
  await settleText(headerStatus(page), "Working");
  await page.getByRole("group", { name: actions.renewal }).waitFor({ state: "detached" });
  // The refusal leaves a chat line, so the agent reads why it must find another way.
  await page
    .getByRole("list", { name: "Messages" })
    .getByText("The action was refused. Find another way.")
    .waitFor();

  await openTask(page, titles.question);
  await settleText(headerStatus(page), "Needs approval");
  const question = page.getByRole("group", { name: actions.question });
  await question.waitFor();
  const shown = (await question.locator(".chat-hold-preview").innerText()).trim();
  if (shown !== questionPreview) throw new Error(`question preview is ${JSON.stringify(shown)}`);
  await question.getByText(questionWarning, { exact: true }).waitFor();
  const send = question.getByRole("button", { name: "Send answer" });
  if (!(await send.isDisabled())) throw new Error("Send answer was enabled with no answer");
  await question.getByRole("textbox", { name: "Your answer" }).fill("Use EUR");
  await send.click();
  await settleText(headerStatus(page), "Working");
  await question.waitFor({ state: "detached" });

  await page.reload();
  await page.getByRole("heading", { level: 1, name: titles.question }).waitFor();
  await settleText(headerStatus(page), "Working");
  await page.getByRole("group", { name: actions.question }).waitFor({ state: "detached" });
}

// A task that names a repository needs the brain's sandbox service, and the
// e2e brain cannot reach one: it answers 503, so the dialog must show the
// refusal and stay open. Everything before that is the dialog's own checking.
async function newTaskFlow(page) {
  await signIn(page);
  await openTasks(page);
  await page.getByRole("button", { name: "New task" }).click();
  const dialog = page.getByRole("dialog", { name: "New task" });
  await dialog.waitFor();
  await dialog.getByText("0 of 200 characters").waitFor();
  if (await dialog.getByRole("button", { name: "Create task" }).isEnabled()) {
    throw new Error("create was enabled without a goal");
  }

  await dialog.getByLabel("Goal").fill("x".repeat(201));
  await dialog.getByText("Keep the goal to 200 characters or fewer.").waitFor();
  if (await dialog.getByRole("button", { name: "Create task" }).isEnabled()) {
    throw new Error("create was enabled with a goal over 200 characters");
  }
  await dialog.getByLabel("Goal").fill("Tidy the shared drive");
  await dialog.getByText("21 of 200 characters").waitFor();

  const repository = dialog.getByLabel("Repository", { exact: true });
  if ((await repository.count()) !== 0) {
    throw new Error("the repository field showed before Advanced was opened");
  }
  await dialog.getByRole("button", { name: "Advanced" }).click();
  await repository.fill("not a repo");
  await dialog.getByText("Use owner/name or an https URL.", { exact: true }).waitFor();
  await repository.fill("upmo-ai/upmo");
  await dialog.getByRole("button", { name: "Create task" }).click();

  await dialog
    .getByRole("alert")
    .getByText("This task needs a sandbox and none is set up yet.", { exact: false })
    .waitFor();
  if (!(await dialog.isVisible())) throw new Error("the dialog closed on a refused task");
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await dialog.waitFor({ state: "hidden" });
  await page.getByRole("heading", { level: 1, name: "Tasks" }).waitFor();
}

async function autoRunApiFlow(page) {
  await signIn(page);
  const agentName = "e2e-flows auto-run agent";
  const listed = await page.request.get(pageUrl("/api/agents"));
  if (!listed.ok()) {
    throw new Error(`listing agents answered ${listed.status()}`);
  }
  for (const existing of await listed.json()) {
    if (existing.name === agentName) {
      const gone = await page.request.delete(pageUrl(`/api/agents/${existing.id}`));
      if (!gone.ok() && gone.status() !== 404) {
        throw new Error(`deleting agent ${existing.id} answered ${gone.status()}`);
      }
    }
  }
  const made = await page.request.post(pageUrl("/api/agents"), {
    data: {
      name: agentName,
      description: "Used by the auto-run API check",
      prompt_overlay: "",
      route: "",
      model_provider: "",
      model_id: "",
      enabled: true,
    },
  });
  if (!made.ok()) {
    throw new Error(`creating agent ${agentName} answered ${made.status()}`);
  }
  const agentId = (await made.json()).id;

  const key = randomUUID();
  const payload = {
    goal: "Auto-run E2E check",
    auto_run: true,
    agent_id: agentId,
  };
  const first = await page.request.post(pageUrl("/api/tasks"), {
    headers: { "Idempotency-Key": key },
    data: payload,
  });
  if (first.status() !== 201) {
    throw new Error(`first auto_run open answered ${first.status()}: ${await first.text()}`);
  }
  const firstBody = await first.json();
  if (
    !firstBody.id ||
    firstBody.runner_owned !== true ||
    firstBody.agent_id !== agentId ||
    firstBody.run_state !== "admitted" ||
    firstBody.can_control !== true
  ) {
    throw new Error(`unexpected first auto_run body: ${JSON.stringify(firstBody)}`);
  }

  const repeat = await page.request.post(pageUrl("/api/tasks"), {
    headers: { "Idempotency-Key": key },
    data: payload,
  });
  if (repeat.status() !== 200) {
    throw new Error(`repeat auto_run open answered ${repeat.status()}: ${await repeat.text()}`);
  }
  const repeatBody = await repeat.json();
  if (
    repeatBody.id !== firstBody.id ||
    repeatBody.runner_owned !== true ||
    repeatBody.run_state !== "admitted"
  ) {
    throw new Error(`unexpected repeat auto_run body: ${JSON.stringify(repeatBody)}`);
  }
  return { id: agentId, name: agentName };
}

async function autoRunUiFlow(page, agent) {
  await openTasks(page);
  await page.getByRole("button", { name: "New task" }).click();
  const dialog = page.getByRole("dialog", { name: "New task" });
  const pickedAgent = dialog.getByLabel("Agent", { exact: true });
  await pickedAgent.waitFor();
  if (!(await dialog.getByRole("switch", { name: /^Auto run\b/ }).isChecked()) || (await pickedAgent.inputValue()) !== agent.name) {
    throw new Error("Auto run did not start with the usable agent selected");
  }
  const goal = "Open an auto-run task from the web";
  await dialog.getByLabel("Goal").fill(goal);
  const opened = page.waitForResponse((response) =>
    response.url() === pageUrl("/api/tasks") && response.request().method() === "POST",
  );
  await dialog.getByRole("button", { name: "Create task" }).click();
  const response = await opened;
  if (response.status() !== 201) throw new Error(`opening from the dialog answered ${response.status()}: ${await response.text()}`);
  const task = await response.json();
  if (task.runner_owned !== true || task.can_edit !== true || task.agent_id !== agent.id || task.budget_micro_usd !== 2_000_000) {
    throw new Error(`unexpected auto-run task from the dialog: ${JSON.stringify(task)}`);
  }
  await page.waitForURL(pageUrl(`/tasks/${task.id}`));
  await page.getByRole("heading", { level: 1, name: goal }).waitFor();
  await page.getByRole("button", { name: "Fail", exact: true }).waitFor();
  if (await page.getByRole("button", { name: "Next phase" }).count()) {
    throw new Error("Next phase showed on a runner-owned task");
  }
  if (await page.getByRole("textbox", { name: "Message this task" }).count()) {
    throw new Error("the manual composer showed on a runner-owned task");
  }

  const taskPath = pageUrl(`/api/tasks/${task.id}`);
  const readTask = async () => {
    const viewed = await page.request.get(taskPath);
    if (!viewed.ok()) throw new Error(`reading the runner task answered ${viewed.status()}`);
    return viewed.json();
  };
  const ended = page.getByText("Ended by the owner. Resume to continue.", { exact: true });
  const resume = page.getByRole("button", { name: "Resume", exact: true });
  await page.getByRole("button", { name: "End", exact: true }).click();
  const stop = page.getByRole("dialog", { name: "Stop this run?" });
  await stop.getByRole("button", { name: "Stop run", exact: true }).click();
  await stop.waitFor({ state: "hidden" });
  await ended.waitFor();
  await resume.waitFor();
  const afterEnd = await readTask();
  if (afterEnd.pause_reason !== "ended" || afterEnd.run_state !== "ended") {
    throw new Error(`unexpected ended task: ${JSON.stringify(afterEnd)}`);
  }

  await page.getByRole("button", { name: "Fund", exact: true }).click();
  const fund = page.getByRole("dialog", { name: "Fund task" });
  const amount = fund.getByLabel("Amount to add (USD)");
  if (await amount.inputValue() !== "2.00") throw new Error("Fund did not default to 2.00 USD");
  await amount.fill("1.25");
  await fund.getByRole("button", { name: "Add funds", exact: true }).click();
  await fund.waitFor({ state: "hidden" });
  const afterFund = await readTask();
  if (afterFund.budget_micro_usd !== 3_250_000 || afterFund.pause_reason !== "ended") {
    throw new Error(`unexpected funded task: ${JSON.stringify(afterFund)}`);
  }

  await resume.click();
  await ended.waitFor({ state: "detached" });
  const afterResume = await readTask();
  if (afterResume.pause_reason !== null) {
    throw new Error(`unexpected resumed task: ${JSON.stringify(afterResume)}`);
  }
}

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});

try {
  const context = await browser.newContext({
    storageState: storagePath,
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  await taskFlow(page, { checkBadges: true, theme: "light" });

  await page.getByTestId("theme-switch").getByText("Dark", { exact: true }).click();
  await page.locator("html[data-theme='dark']").waitFor();
  await taskFlow(page, { checkBadges: false, theme: "dark" });
  await changeFlow(page);
  await approvalFlow(page);
  await newTaskFlow(page);
  const agent = await autoRunApiFlow(page);
  await autoRunUiFlow(page, agent);

  console.log("task flow passed");
} finally {
  await browser.close();
}
