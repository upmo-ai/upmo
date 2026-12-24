import { createRequire } from "node:module";
import { openAccountItem, signInWithPassword, stepUpWithPasskey } from "./session.mjs";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 and pg here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");
const { Client } = require("pg");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}
const at = (path) => new URL(path, url).href;

// The dev database of the compose stack, reached on the compose network.
const databaseUrl = "postgres://upmo:upmo@postgres:5432/upmo";

// An admin with a password and no passkey, invited by the owner through the live API.
const patEmail = "pat.password@example.com";
const patName = "Pat Password";
const patPassword = "pat correct horse battery";
const run = Date.now().toString(36);
const teamName = `e2e-pw-${run}`;

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});
const db = new Client({ connectionString: databaseUrl });
await db.connect();

// The step-up is fresh for ten minutes: put Pat's sign-in eleven minutes back.
async function ageSession(userId) {
  await db.query("UPDATE identity.sessions SET signed_in_at = now() - interval '11 minutes' WHERE user_id = $1", [userId]);
}

// A sign-in link for Pat as an Admin: a new invite, or on a rerun a fresh invite or reset link.
async function patLink(request) {
  const roles = await (await request.get(at("/api/roles"))).json();
  const adminRole = roles.find((role) => role.system === "admin");
  if (!adminRole) throw new Error("no admin role to invite with");
  const invited = await request.post(at("/api/members"), {
    data: { email: patEmail, name: patName, role_id: adminRole.id },
  });
  if (invited.ok()) return (await invited.json()).token;
  if (invited.status() !== 409) throw new Error(`inviting Pat answered ${invited.status()}`);
  const members = await (await request.get(at("/api/members"))).json();
  const pat = members.find((person) => person.email === patEmail);
  if (!pat) throw new Error("Pat could not be found after a refused invite");
  for (const kind of ["invite-link", "reset-link"]) {
    const linked = await request.post(at(`/api/members/${pat.id}/${kind}`));
    if (linked.ok()) return (await linked.json()).token;
  }
  throw new Error("no sign-in link for Pat");
}

let page;
// Every answer this check counts, by method and path.
const answers = [];
try {
  const admin = await browser.newContext({ viewport: { width: 1280, height: 800 }, colorScheme: "light", reducedMotion: "reduce" });
  const ada = await admin.newPage();
  await signInWithPassword(ada, url);
  // A password session on a passkey account invites nobody until a passkey step-up.
  const adminRole = (await (await ada.request.get(at("/api/roles"))).json()).find((role) => role.system === "admin");
  const refused = await ada.request.post(at("/api/members"), {
    data: { email: patEmail, name: patName, role_id: adminRole?.id },
  });
  const refusedError = refused.status() === 403 ? (await refused.json()).error : "";
  if (refusedError !== "sign in again") {
    throw new Error(`a password session invite answered ${refused.status()} ${JSON.stringify(refusedError)}, want 403 sign in again`);
  }
  await stepUpWithPasskey(ada);
  const token = await patLink(ada.request);
  if (typeof token !== "string" || token === "") throw new Error("Pat's link has no token");
  await admin.close();

  const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, colorScheme: "light", reducedMotion: "reduce" });
  page = await context.newPage();
  const cdp = await context.newCDPSession(page);
  await cdp.send("WebAuthn.enable");
  const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2",
      ctap2Version: "ctap2_1",
      transport: "internal",
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  });

  page.on("response", (response) => {
    const answer = { method: response.request().method(), path: new URL(response.url()).pathname, status: response.status() };
    answers.push(answer);
    if (answer.method !== "GET" && answer.status >= 400) response.text().then((body) => (answer.body = body), () => undefined);
  });
  const statuses = (method, path) => answers.filter((a) => a.method === method && a.path === path).map((a) => a.status);

  // 1. Pat joins with a passkey, sets a password, then removes the passkey: a password-only account.
  await page.goto(at(`/login/link#${token}`), { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("button", { name: "Create your passkey" }).click({ noWaitAfter: true });
  await page.getByRole("heading", { level: 1, name: "Home" }).waitFor({ timeout: 15_000 });
  const patId = (await (await page.request.get(at("/api/session"))).json()).user_id;

  await openAccountItem(page, "Security");
  const passkeys = page.getByRole("list", { name: "Passkeys" }).getByRole("listitem");
  await passkeys.first().waitFor();
  const setPassword = page.getByRole("button", { name: "Set password" });
  const changePassword = page.getByRole("button", { name: "Change password" });
  await setPassword.or(changePassword).waitFor();
  const setting = await setPassword.isVisible();
  await (setting ? setPassword : changePassword).click();
  const passwordDialog = page.getByRole("dialog");
  await passwordDialog.getByLabel("New password").fill(patPassword);
  await passwordDialog.getByRole("button", { name: setting ? "Set password" : "Change password" }).click();
  await passwordDialog.waitFor({ state: "hidden" });
  await changePassword.waitFor();

  await passkeys.first().getByRole("button", { name: "Remove" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Remove passkey" }).click();
  await page.getByRole("dialog").waitFor({ state: "hidden" });
  await passkeys.first().waitFor({ state: "detached" });
  await cdp.send("WebAuthn.removeVirtualAuthenticator", { authenticatorId });
  // Pat's link session needs one passkey step-up to set the password; the
  // removal right after rides on it.
  const joined = {
    password: statuses("PUT", "/api/password"),
    finish: statuses("POST", "/api/passkeys/step-up/finish"),
    remove: answers.filter((a) => a.method === "DELETE" && a.path.startsWith("/api/passkeys/")).map((a) => a.status),
  };
  if (JSON.stringify(joined) !== JSON.stringify({ password: [403, 204], finish: [204], remove: [200] })) {
    throw new Error(`step 1: the link session answered ${JSON.stringify(joined)}`);
  }

  // 2. A stale team create asks for the password once, in the shell's dialog, and is sent again.
  await ageSession(patId);
  const before = answers.length;
  await page.goto(at("/admin/teams"), { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByLabel("Team name").fill(teamName);
  await page.getByRole("button", { name: "New team" }).click();
  const confirm = page.getByRole("dialog", { name: "Confirm your password" });
  await confirm.waitFor();
  await confirm.getByLabel("Password", { exact: true }).fill(patPassword);
  await confirm.getByRole("button", { name: "Confirm password" }).click();
  await page.getByRole("table", { name: "Teams" }).getByText(teamName, { exact: true }).waitFor();
  const teams = answers.slice(before);
  const seen = (method, path) => teams.filter((a) => a.method === method && a.path === path).map((a) => a.status);
  const checks = {
    options: seen("POST", "/api/passkeys/step-up/options"),
    verify: seen("POST", "/api/session/verify/password"),
    teams: seen("POST", "/api/teams"),
    finish: seen("POST", "/api/passkeys/step-up/finish"),
  };
  if (
    JSON.stringify(checks) !== JSON.stringify({ options: [409], verify: [204], teams: [403, 200], finish: [] })
  ) {
    throw new Error(`step 2: the password step-up answered ${JSON.stringify(checks)}`);
  }

  // 3. A stale invite, canceled in the dialog: nothing changes and no link shows.
  await ageSession(patId);
  await page.goto(at("/admin"), { waitUntil: "domcontentloaded", timeout: 30_000 });
  const inviteEmail = `e2e-pw-${run}@example.com`;
  const inviteName = `Invite ${run}`;
  await page.getByLabel("Email", { exact: true }).fill(inviteEmail);
  await page.getByLabel("Name", { exact: true }).fill(inviteName);
  await page.getByRole("combobox", { name: "Invite role" }).click();
  await page.getByRole("option", { name: "Member", exact: true }).click();
  await page.getByRole("button", { name: "Invite", exact: true }).click();
  await confirm.waitFor();
  await confirm.getByRole("button", { name: "Cancel" }).click();
  await confirm.waitFor({ state: "hidden" });
  await page.getByRole("alert").filter({ hasText: "Nothing was changed." }).waitFor();
  const kept = [await page.getByLabel("Email", { exact: true }).inputValue(), await page.getByLabel("Name", { exact: true }).inputValue()];
  if (kept[0] !== inviteEmail || kept[1] !== inviteName) {
    throw new Error(`step 3: the invite form holds ${JSON.stringify(kept)}`);
  }
  if ((await page.getByLabel("Invite link").count()) !== 0) {
    throw new Error("step 3: a canceled invite shows an Invite link");
  }
  if ((await page.locator("body").innerText()).includes("/login/link#")) {
    throw new Error("step 3: a canceled invite shows a sign-in link");
  }
  const invites = statuses("POST", "/api/members");
  if (JSON.stringify(invites) !== JSON.stringify([403])) {
    throw new Error(`step 3: POST /api/members answered ${JSON.stringify(invites)}, want [403]`);
  }

  console.log("password: a password-only admin steps up in the shell dialog, and a canceled invite changes nothing");
} catch (err) {
  if (page) {
    const text = await page.locator("body").innerText().catch(() => "");
    console.error(text.slice(0, 2000));
  }
  console.error(JSON.stringify(answers.filter((answer) => answer.method !== "GET")));
  throw err;
} finally {
  await db.query("DELETE FROM identity.teams WHERE name = $1", [teamName]).catch(() => undefined);
  await db.end();
  await browser.close();
}
