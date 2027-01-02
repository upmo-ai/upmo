import { createRequire } from "node:module";
import { signInWithPassword } from "./session.mjs";

const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});

try {
  // No saved state: a fresh password sign-in, so an earlier check's step-up on
  // the shared session cannot make this one fresh already.
  const context = await browser.newContext({
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  // A password session on a passkey account: grant writes need the step-up prompt.
  const stepUps = [];
  const connectionTests = [];
  // A passkey account keeps the passkey path: no password dialog and no password verify.
  let passwordVerifies = 0;
  const passwordDialog = page.getByRole("dialog", { name: "Confirm your password" });
  const keptPasskeyPath = async (step) => {
    if (passwordVerifies !== 0 || (await passwordDialog.count()) !== 0) {
      throw new Error(`${step} asked for the password: ${passwordVerifies} verify request(s), want 0, and no dialog`);
    }
  };
  page.on("request", (request) => {
    const path = new URL(request.url()).pathname;
    if (path.startsWith("/api/connectors/test")) {
      connectionTests.push(`${request.method()} ${request.url()}`);
    }
    if (request.method() === "POST" && path === "/api/session/verify/password") passwordVerifies += 1;
  });
  page.on("response", (response) => {
    if (response.request().method() === "POST" && new URL(response.url()).pathname === "/api/passkeys/step-up/finish") {
      stepUps.push(response.status());
    }
  });
  await signInWithPassword(page, url);

  const notice = "Not enforced yet. Agents do not use connectors yet, so these permissions are saved but not applied.";
  const githubTile = page.getByRole("button", { name: "GitHub", exact: true });
  const added = githubTile.getByText("Added", { exact: true });
  const grantPut = () =>
    page.waitForResponse(
      (response) => response.request().method() === "PUT" && new URL(response.url()).pathname === "/api/connector-grants/github" && response.ok(),
    );
  const rulesPut = () =>
    page.waitForResponse(
      (response) => response.request().method() === "PUT" && new URL(response.url()).pathname === "/api/connectors/github/rules",
    );
  const githubRules = page.getByRole("group", { name: "GitHub rules" });
  const showsRules = async (...badges) => {
    for (const badge of badges) await githubRules.getByText(badge, { exact: true }).waitFor();
  };

  // The live list says the permissions are saved but not applied yet.
  await page.goto(new URL("/connectors", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Connectors" }).waitFor();
  await page.getByText(notice, { exact: true }).waitFor();
  await page
    .getByText("GitHub, email, calendar and any MCP server. Choose what agents may do with each connector.", { exact: true })
    .waitFor();

  // Connect GitHub through the wizard. The live brain has no connection test and
  // takes no credentials, so the wizard is Tool, Permissions and Review. The
  // rules row then shows the rules the brain stores for the new grant.
  await page.goto(new URL("/connectors/new", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Connect a tool" }).waitFor();
  // The live stepper, not the stub wizard painted before the probe answers.
  await page.getByText("Review", { exact: true }).waitFor();
  if ((await added.count()) !== 0) {
    throw new Error("GitHub tile says Added before GitHub was connected");
  }
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByRole("radio", { name: "Allow", exact: true }).check();
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByText(notice, { exact: true }).waitFor();
  await page.getByText("Upmo does not test the connection.", { exact: true }).waitFor();
  const testTexts = await page.getByText("Test connection").count();
  if (testTexts !== 0) {
    throw new Error(`live connector wizard shows "Test connection" ${testTexts} time(s), want 0`);
  }
  const saved = grantPut();
  await page.getByRole("button", { name: "Connect tool" }).click();
  const created = await saved;
  // A create sends no If-Match, so it can never overwrite a saved grant.
  if (created.request().headers()["if-match"] !== undefined) {
    throw new Error(`Connect tool sent If-Match ${created.request().headers()["if-match"]}, want none`);
  }
  if (connectionTests.length !== 0) {
    throw new Error(`live connector wizard called the connection test: ${connectionTests.join(", ")}`);
  }
  if (stepUps.length !== 1 || stepUps[0] !== 204) {
    throw new Error(`Connect tool ran the step-up prompt ${stepUps.length} time(s) (${stepUps.join(", ")}), want once with 204`);
  }
  await keptPasskeyPath("Connect tool");
  const description = page.getByText("Repositories, issues and pull requests", { exact: true });
  await description.waitFor();
  await page.getByTestId("connector-card-github").getByText("Allow", { exact: true }).waitFor();
  await page.getByText("Loading rules").waitFor({ state: "detached", timeout: 20000 });
  await showsRules("Read: Allow", "Change: Allow", "Delete: Ask first");

  // Save the read rule, then read it back from the brain after a reload.
  await page.getByRole("button", { name: "Edit rules for GitHub" }).click();
  const rulesDialog = page.getByRole("dialog", { name: "GitHub rules" });
  await rulesDialog.getByRole("radiogroup", { name: "Read rule" }).getByText("Ask first", { exact: true }).click();
  const rulesSaved = rulesPut();
  await rulesDialog.getByRole("button", { name: "Save rules" }).click();
  const rulesResponse = await rulesSaved;
  if (rulesResponse.status() !== 200) {
    throw new Error(`Save rules answered ${rulesResponse.status()}, want 200`);
  }
  if (rulesResponse.request().postData() !== JSON.stringify({ read: "ask" })) {
    throw new Error(`Save rules sent ${rulesResponse.request().postData()}, want only the read rule`);
  }
  await rulesDialog.waitFor({ state: "hidden" });
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await showsRules("Read: Ask first", "Change: Allow", "Delete: Ask first");
  if (stepUps.length !== 1) {
    throw new Error(`Save rules ran the step-up prompt again: ${stepUps.length} step-ups, want 1`);
  }
  await keptPasskeyPath("Save rules");

  await page.setViewportSize({ width: 360, height: 800 });
  await page.getByRole("heading", { level: 1, name: "Connectors" }).waitFor();
  await page.getByText(notice, { exact: true }).waitFor();
  await page.waitForTimeout(1000);
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  );
  if (overflow > 0) {
    throw new Error(`connectors page scrolls sideways on a phone by ${overflow}px`);
  }

  // Add connector again: GitHub is marked Added and opens its saved permissions in edit mode.
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.getByRole("link", { name: "Add connector" }).click();
  await added.waitFor();
  await githubTile.click();
  await page.waitForURL((current) => current.pathname === "/connectors/github/edit");
  await page.getByRole("heading", { level: 1, name: "Edit GitHub permissions" }).waitFor();
  if (!(await page.getByRole("radio", { name: "Allow", exact: true }).isChecked())) {
    throw new Error("edit from the picker did not open the saved Allow, it shows the defaults");
  }
  await page.getByRole("radio", { name: "Block", exact: true }).check();
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByText(notice, { exact: true }).waitFor();
  const edited = grantPut();
  await page.getByRole("button", { name: "Save permissions" }).click();
  const editResponse = await edited;
  if (editResponse.request().headers()["if-match"] !== "*") {
    throw new Error(`Save permissions sent If-Match ${editResponse.request().headers()["if-match"]}, want *`);
  }
  await page.getByTestId("connector-card-github").getByText("Block", { exact: true }).waitFor();
  // A grant edit keeps the read rule; the change rule is the grant's.
  await showsRules("Read: Ask first", "Change: Block");
  if (stepUps.length !== 1) {
    throw new Error(`Save permissions ran the step-up prompt again: ${stepUps.length} step-ups, want 1`);
  }
  await keptPasskeyPath("Save permissions");

  // Leave the connector as it was found. Scope to the GitHub card: the wizard
  // connects GitHub, and the Disconnect step must always run against it.
  await page.getByTestId("connector-card-github").getByRole("button", { name: "Disconnect" }).click();
  await page
    .getByRole("dialog")
    .getByText("This deletes your saved permissions for GitHub. Agents cannot use GitHub without them.", { exact: true })
    .waitFor();
  await page.getByRole("dialog").getByRole("button", { name: "Disconnect connector" }).click();
  await page.getByRole("dialog").waitFor({ state: "hidden" });
  await page.getByTestId("connector-card-github").waitFor({ state: "detached" });
  await page.locator(".upmo-toaster").getByText("Connector disconnected.", { exact: true }).first().waitFor();
  // The step-up is fresh for ten minutes, so the gated delete needed no second prompt.
  if (stepUps.length !== 1) {
    throw new Error(`Disconnect ran the step-up prompt again: ${stepUps.length} step-ups, want 1`);
  }
  await keptPasskeyPath("Disconnect");

  // Re-add: GitHub is no longer marked, starts from the wizard defaults, All
  // plus Ask, and its read rule starts at Allow again.
  await page.getByRole("link", { name: "Add connector" }).click();
  await page.getByRole("heading", { level: 1, name: "Connect a tool" }).waitFor();
  await added.waitFor({ state: "detached" });
  await page.getByRole("button", { name: "Continue" }).click();
  for (const name of ["All resources in this tool", "Ask first"]) {
    if (!(await page.getByRole("radio", { name, exact: true }).isChecked())) {
      throw new Error(`re-added GitHub does not start with "${name}" checked`);
    }
  }
  await page.getByRole("button", { name: "Continue" }).click();
  const readded = grantPut();
  await page.getByRole("button", { name: "Connect tool" }).click();
  await readded;
  await showsRules("Read: Allow", "Change: Ask first", "Delete: Ask first");
  if (connectionTests.length !== 0) {
    throw new Error(`live connector wizard called the connection test: ${connectionTests.join(", ")}`);
  }

  await page.getByTestId("connector-card-github").getByRole("button", { name: "Disconnect" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Disconnect connector" }).click();
  await page.getByRole("dialog").waitFor({ state: "hidden" });
  await page.getByRole("heading", { level: 3, name: "Connect your tools" }).waitFor();
  if (stepUps.length !== 1 || stepUps[0] !== 204) {
    throw new Error(`the connectors check ran the step-up prompt ${stepUps.length} time(s) (${stepUps.join(", ")}), want once with 204`);
  }
  await keptPasskeyPath("Disconnect again");

  console.log("connectors check passed");
} finally {
  await browser.close();
}
