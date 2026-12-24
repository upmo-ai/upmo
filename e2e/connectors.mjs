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

  // Connect GitHub through the wizard. The live brain has no connection test and
  // takes no credentials, so the wizard is Tool, Permissions and Review. Against
  // the live brain the rules routes do not exist yet, so the page must say so
  // instead of inventing rules.
  await page.goto(new URL("/connectors/new", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Connect a tool" }).waitFor();
  // The live stepper, not the stub wizard painted before the probe answers.
  await page.getByText("Review", { exact: true }).waitFor();
  for (let step = 0; step < 2; step += 1) {
    await page.getByRole("button", { name: "Continue" }).click();
  }
  await page.getByText("Upmo does not test the connection. Agents get these permissions when you save.").waitFor();
  const testTexts = await page.getByText("Test connection").count();
  if (testTexts !== 0) {
    throw new Error(`live connector wizard shows "Test connection" ${testTexts} time(s), want 0`);
  }
  const saved = page.waitForResponse(
    (response) => response.request().method() === "PUT" && new URL(response.url()).pathname === "/api/connector-grants/github" && response.ok(),
  );
  await page.getByRole("button", { name: "Connect tool" }).click();
  await saved;
  if (connectionTests.length !== 0) {
    throw new Error(`live connector wizard called the connection test: ${connectionTests.join(", ")}`);
  }
  if (stepUps.length !== 1 || stepUps[0] !== 204) {
    throw new Error(`Connect tool ran the step-up prompt ${stepUps.length} time(s) (${stepUps.join(", ")}), want once with 204`);
  }
  await keptPasskeyPath("Connect tool");
  const description = page.getByText("Repositories, issues and pull requests", { exact: true });
  await description.waitFor();
  await page.getByText("Loading rules").waitFor({ state: "detached", timeout: 20000 });

  await page.setViewportSize({ width: 360, height: 800 });
  await page.getByRole("heading", { level: 1, name: "Connectors" }).waitFor();
  await page.waitForTimeout(1000);
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  );
  if (overflow > 0) {
    throw new Error(`connectors page scrolls sideways on a phone by ${overflow}px`);
  }

  // Leave the connector as it was found. Scope to the GitHub card: the wizard
  // connects GitHub, and the Disconnect step must always run against it.
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.getByTestId("connector-card-github").getByRole("button", { name: "Disconnect" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Disconnect connector" }).click();
  await page.getByRole("dialog").waitFor({ state: "hidden" });
  await page.getByTestId("connector-card-github").waitFor({ state: "detached" });
  // The step-up is fresh for ten minutes, so the gated delete needed no second prompt.
  if (stepUps.length !== 1) {
    throw new Error(`Disconnect ran the step-up prompt again: ${stepUps.length} step-ups, want 1`);
  }
  await keptPasskeyPath("Disconnect");

  console.log("connectors check passed");
} finally {
  await browser.close();
}
