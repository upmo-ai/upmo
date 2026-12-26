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

// What e2e/seed-tasks.sql gives the feed when this flow runs, after bell.mjs
// dismissed only the question: three pending approvals (0003, 0008, 0009,
// carded, so none is also under Underway), one live proposal, and the nine
// seeded tasks. Underway is updated_at newest first without the carded three,
// Recent is the Done and Failed ones. Nothing here decides an approval or
// starts a task: Start is cancelled, so flows.mjs finds the data as seeded.
const approvalActions = [
  "Email the October supplier statements to ap@supplier.example",
  "Send the renewal notice to billing@registrar.example",
  "Which currency should the October invoices use?",
];
const proposalTitle = "Archive the October statements";
const underway = [
  "Draft the October summary",
  "Close the books for October",
  "Plan the launch email",
  "Sort the morning mail",
];
const recent = ["Reconcile the accounts", "Close the week for Kodeeo Limited"];

function region(page, name) {
  return page.getByRole("region", { name });
}

// The tile's own title element, not the row's whole text (status and cost).
async function rowTitles(list) {
  return (await list.locator(".task-tile-title").allInnerTexts()).map((text) => text.replace(/\s+/g, " ").trim());
}

async function expectTitles(page, list, want) {
  const deadline = Date.now() + 10_000;
  let titles = [];
  while (Date.now() < deadline) {
    titles = await rowTitles(list);
    if (JSON.stringify(titles) === JSON.stringify(want)) return;
    await page.waitForTimeout(100);
  }
  throw new Error(`rows ${JSON.stringify(titles)}, expected ${JSON.stringify(want)}`);
}

// identity.mjs checks the same at 360 px on other pages; here it is the whole
// feed, cards, rows and buttons included.
async function expectFits(page) {
  const result = await page.evaluate(() => {
    const viewport = window.innerWidth;
    const scroll = document.documentElement.scrollWidth;
    if (scroll <= viewport) return { ok: true, viewport, scroll };
    let worst = null;
    for (const el of document.body.querySelectorAll("*")) {
      const right = el.getBoundingClientRect().right;
      if (!worst || right > worst.right) {
        const text = (el.textContent ?? "").replace(/\s+/g, " ").trim().slice(0, 80);
        worst = { right: Math.round(right), tag: el.tagName, className: String(el.className), text };
      }
    }
    return { ok: false, viewport, scroll, worst };
  });
  if (!result.ok) {
    throw new Error(`/ scrolls sideways at 360 px: ${JSON.stringify(result)}`);
  }
}

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});

try {
  const context = await browser.newContext({
    storageState: storagePath,
    viewport: { width: 1280, height: 900 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  // The shell renders Home only once /api/session answers, so wait for Home or
  // the login form before deciding whether a password sign-in is needed.
  await page.goto(new URL("/", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  const home = page.getByRole("heading", { level: 1, name: "Home" });
  await home.or(page.getByLabel("Email")).waitFor({ timeout: 30_000 });
  if (!(await home.isVisible())) {
    await signInWithPassword(page, url);
  }

  // Part 1: one card per pending approval, each with its Open task link.
  const approvals = region(page, "Needs your approval");
  const cards = approvals.getByRole("group");
  await cards.first().waitFor();
  const actions = await cards.allInnerTexts();
  for (const action of approvalActions) {
    if (!actions.some((text) => text.includes(action))) {
      throw new Error(`no approval card for ${JSON.stringify(action)} in ${JSON.stringify(actions)}`);
    }
  }
  const openLinks = await approvals.getByRole("link", { name: "Open task" }).all();
  if (openLinks.length !== approvalActions.length) {
    throw new Error(`${openLinks.length} Open task links, expected ${approvalActions.length}`);
  }

  // Part 3: the task rows, the tile of the Tasks page, in list order.
  await expectTitles(page, region(page, "Underway").getByRole("listitem"), underway);
  await expectTitles(page, region(page, "Recent").getByRole("listitem"), recent);
  if ((await page.getByRole("link", { name: "All tasks" }).count()) !== 1) {
    throw new Error("no single All tasks link");
  }

  // Part 2: Start opens the New task dialog with the proposal's title as the
  // goal; Cancel leaves the proposal live and starts nothing.
  const proposals = region(page, "Proposed for you");
  const row = proposals.getByRole("listitem").filter({ hasText: proposalTitle });
  await row.getByRole("button", { name: "Start" }).click();
  const dialog = page.getByRole("dialog", { name: "New task" });
  await dialog.waitFor();
  const goal = dialog.getByLabel(/Goal/);
  if ((await goal.inputValue()) !== proposalTitle) {
    throw new Error(`goal is ${JSON.stringify(await goal.inputValue())}, expected the proposal title`);
  }
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await dialog.waitFor({ state: "detached" });
  await row.waitFor();
  await page.reload();
  await region(page, "Proposed for you").getByRole("listitem").filter({ hasText: proposalTitle }).waitFor();

  // The whole feed fits a 360 px screen without a sideways scroll.
  await page.setViewportSize({ width: 360, height: 800 });
  await home.waitFor();
  await region(page, "Recent").getByRole("listitem").first().waitFor();
  await expectFits(page);

  await context.close();
  console.log("home check passed");
} finally {
  await browser.close();
}
