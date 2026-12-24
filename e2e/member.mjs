import { stepUpWithPasskey } from "./session.mjs";

/**
 * A person with the member role, signed in in their own browser context.
 *
 * The admin's page invites them through the live API: a rerun meets the member
 * again and asks for a fresh link instead. The member signs in with a passkey
 * made by a virtual authenticator, as a person does on their own machine. The
 * caller closes the context it gets back.
 */
export async function memberPage(browser, page, email, name) {
  const url = process.env.WEB_URL;
  if (!url) throw new Error("WEB_URL is not set");
  const at = (path) => new URL(path, url).href;

  const roles = await (await page.request.get(at("/api/roles"))).json();
  const memberRole = roles.find((role) => role.system === "member");
  if (!memberRole) throw new Error("no member role to invite with");

  let token;
  await stepUpWithPasskey(page);
  const invited = await page.request.post(at("/api/members"), {
    data: { email, name, role_id: memberRole.id },
  });
  if (invited.ok()) {
    token = (await invited.json()).token;
  } else if (invited.status() === 409) {
    // A rerun's member exists: a fresh invite link if they never joined, a reset link if they did.
    const members = await (await page.request.get(at("/api/members"))).json();
    const member = members.find((person) => person.email === email);
    if (!member) throw new Error("the member could not be found after a refused invite");
    for (const kind of ["invite-link", "reset-link"]) {
      const linked = await page.request.post(at(`/api/members/${member.id}/${kind}`));
      if (linked.ok()) {
        token = (await linked.json()).token;
        break;
      }
    }
  } else {
    throw new Error(`inviting the member answered ${invited.status()}`);
  }
  if (!token) throw new Error("no sign-in link for the member");

  const context = await browser.newContext({
    viewport: { width: 1280, height: 800 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const member = await context.newPage();
  const cdp = await context.newCDPSession(member);
  await cdp.send("WebAuthn.enable");
  await cdp.send("WebAuthn.addVirtualAuthenticator", {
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
  await member.goto(at(`/login/link#${token}`), { waitUntil: "domcontentloaded", timeout: 30_000 });
  await member.getByRole("button", { name: "Create your passkey" }).click({ noWaitAfter: true });
  await member.getByRole("heading", { level: 1, name: "Home" }).waitFor({ timeout: 15_000 });
  return { context, page: member };
}
