import { createRequire } from "node:module";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}

// Password set by e2e/passkeys.mjs on the bootstrap person.
const email = "ada@example.com";
const password = "correct horse battery";

// The chats e2e/seed-chats.sql gives the person, newest first. The brain
// derives each title from the chat's first user line.
const closeTitle = "What should the October close check first?";
const pricesTitle = "Summarize the supplier prices";

const viewport = { width: 1280, height: 900 };

// A message in the shell's message area; an earlier toast with the same text may still be there.
async function toast(on, text) {
  await on.locator(".upmo-toaster").getByText(text, { exact: true }).first().waitFor();
}

async function until(label, read, timeout = 5000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    last = await read();
    if (last.ok) return last;
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  throw new Error(`${label}: ${JSON.stringify(last)}`);
}

// The composer, hint included, sits inside the viewport, near its foot because
// the page fills the height, and the document does not scroll. The layout
// settles after the sidebar and fonts load, so poll.
async function expectComposerOnScreen(page, label) {
  await until(`${label} composer`, () =>
    page.evaluate((footGap) => {
      const composer = document.querySelector(".chat-composer-wrap .upmo-composer");
      if (!composer) return { ok: false, reason: "composer missing" };
      const box = composer.getBoundingClientRect();
      const scroller = document.scrollingElement;
      const inside = box.top >= 0 && box.bottom <= window.innerHeight;
      const fits = scroller.scrollHeight <= window.innerHeight;
      const filled = window.innerHeight - box.bottom <= footGap;
      return {
        ok: inside && fits && filled,
        top: Math.round(box.top),
        bottom: Math.round(box.bottom),
        innerHeight: window.innerHeight,
        scrollHeight: scroller.scrollHeight,
      };
    }, 64),
  );
}

// On a viewport too short for the chat page's floor, the route's main scrolls.
// Scroll the composer into view the way a user reaches it, then check the whole
// composer, Send included, is inside the viewport. Only main may have scrolled:
// a clipped (overflow hidden) ancestor that had to scroll would mean the user
// has no way to get there.
async function expectComposerReachable(page, label) {
  const before = await until(`${label} scrolls`, () =>
    page.evaluate(() => {
      const main = document.querySelector(".upmo-app-frame__main");
      return { ok: main.scrollHeight > main.clientHeight, scrollHeight: main.scrollHeight, clientHeight: main.clientHeight };
    }),
  );
  if (!before.ok) throw new Error(`${label}: main does not scroll`);
  await page.evaluate(() => {
    document.querySelector(".chat-composer-wrap").scrollIntoView({ block: "end" });
  });
  await until(`${label} composer reachable`, () =>
    page.evaluate(() => {
      const composer = document.querySelector(".chat-composer-wrap .upmo-composer");
      const send = document.querySelector(".chat-composer-wrap button[aria-label='Send']");
      const box = composer.getBoundingClientRect();
      const sendBox = send.getBoundingClientRect();
      const main = document.querySelector(".upmo-app-frame__main");
      const clipped = [];
      for (let el = composer.parentElement; el && el !== main; el = el.parentElement) {
        if (el.scrollTop !== 0) clipped.push(el.className);
      }
      const inside = (b) => b.top >= 0 && b.bottom <= window.innerHeight;
      return {
        ok: inside(box) && inside(sendBox) && clipped.length === 0,
        composer: [Math.round(box.top), Math.round(box.bottom)],
        send: [Math.round(sendBox.top), Math.round(sendBox.bottom)],
        innerHeight: window.innerHeight,
        clipped,
      };
    }),
  );
}

function messageLog(page) {
  return page.getByRole("log", { name: "Messages" });
}

// Sends a line and waits for the stored line itself. The brain answers 202 and
// writes no assistant line yet, so the wait ends there: no thinking line stays
// behind and the log is never busy for good.
async function send(page, text) {
  const draft = page.getByRole("textbox", { name: "Message" });
  await draft.fill(text);
  await draft.press("Enter");
  await messageLog(page).getByText(text, { exact: true }).waitFor();
  await until(`no pending after ${text}`, () =>
    messageLog(page).evaluate((log) => ({
      ok: log.getAttribute("aria-busy") === "false" && !log.textContent.includes("Thinking"),
      busy: log.getAttribute("aria-busy"),
    })),
  );
}

// The thread, not the page, holds the history: it overflows, it sits at the
// newest message, and the main region has nothing to scroll.
async function expectThreadAtNewest(page, label) {
  await until(`${label} thread`, () =>
    messageLog(page).evaluate((log) => {
      const main = document.querySelector(".upmo-app-frame__main");
      const left = log.scrollHeight - log.scrollTop - log.clientHeight;
      return {
        ok: log.scrollHeight > log.clientHeight && left <= 2 && main.scrollHeight <= main.clientHeight,
        left: Math.round(left),
        logScroll: [log.scrollHeight, log.clientHeight],
        mainScroll: [main.scrollHeight, main.clientHeight],
      };
    }),
  );
}

// At the newest position the last message clears the foot of the list by its
// bottom padding (24px) and the scrollbar by the inline-end padding (8px), so
// the composer below and the "Jump to newest" pill are not drawn over it. The
// message's own bottom margin comes on top, so 24px is the floor.
async function expectLastMessageClear(page, label) {
  await until(`${label} last message`, () =>
    messageLog(page).evaluate((log) => {
      const messages = log.querySelectorAll(".upmo-chat-msg");
      const last = messages[messages.length - 1];
      if (!last) return { ok: false, reason: "no message" };
      const box = last.getBoundingClientRect();
      const view = log.getBoundingClientRect();
      const below = view.top + log.clientHeight - box.bottom;
      const aside = view.left + log.clientWidth - box.right;
      // The point just inside the message's lower edge is the message itself,
      // not the composer or another control drawn over it.
      const hit = document.elementFromPoint(box.left + box.width / 2, box.bottom - 2);
      return {
        ok: below >= 24 && aside >= 8 && Boolean(hit && last.contains(hit)),
        below: Math.round(below),
        aside: Math.round(aside),
        hit: hit ? hit.className : null,
      };
    }),
  );
}

// main carries the page inset (Mantine reads --app-shell-padding). The chat
// page fills the height and drops that padding, then puts it back, so its inset
// must equal the one of any other route at the same viewport.
async function mainInset(page) {
  return page.evaluate(() => {
    const style = getComputedStyle(document.querySelector(".upmo-app-frame__main"));
    return {
      top: style.paddingTop,
      right: style.paddingRight,
      bottom: style.paddingBottom,
      left: style.paddingLeft,
    };
  });
}

async function expectChatInsetMatchesTasks(page, label) {
  await page.goto(new URL("/tasks", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Tasks" }).waitFor();
  const tasks = await mainInset(page);
  await page.goto(new URL("/chat", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Chat" }).waitFor();
  const chat = await mainInset(page);
  if (tasks.left === "0px" || tasks.right === "0px" || tasks.bottom === "0px") {
    throw new Error(`${label}: the Tasks page has no inset to compare with, ${JSON.stringify(tasks)}`);
  }
  if (JSON.stringify(chat) !== JSON.stringify(tasks)) {
    throw new Error(`${label}: chat inset ${JSON.stringify(chat)}, Tasks inset ${JSON.stringify(tasks)}`);
  }
}

// The chat list drawer: whether it is open, whether a reader or the keyboard
// can reach it, and where it sits on screen.
async function drawer(page) {
  return page.evaluate(() => {
    const list = document.querySelector("#chat-list");
    const box = list.getBoundingClientRect();
    return {
      open: list.getAttribute("data-open") === "true",
      inert: list.hasAttribute("inert"),
      opacity: getComputedStyle(list).opacity,
      left: Math.round(box.left),
      right: Math.round(box.right),
      width: window.innerWidth,
    };
  });
}

const drawerShut = (d) => !d.open && d.inert && d.opacity === "0";
const drawerOpen = (d) => d.open && !d.inert && d.opacity === "1" && d.left >= 0 && d.right <= d.width;

async function expectNoSideScroll(page, label) {
  await until(`${label} side scroll`, () =>
    page.evaluate(() => ({
      ok: document.scrollingElement.scrollWidth <= window.innerWidth,
      scrollWidth: document.scrollingElement.scrollWidth,
      innerWidth: window.innerWidth,
    })),
  );
}

// UPM-507: focused Search chats fills its wrapper, and its focus ring (the
// design-system 2px outline at 2px offset) is drawn whole: no ancestor that
// clips its overflow cuts the ring on any side, so it does not look shifted.
async function expectSearchRing(page, label) {
  await until(`${label} search ring`, () =>
    page.evaluate(() => {
      const input = document.querySelector(".chat-search input");
      const box = input.getBoundingClientRect();
      const wrap = document.querySelector(".chat-search").getBoundingClientRect();
      const style = getComputedStyle(input);
      const reach = parseFloat(style.outlineWidth) + parseFloat(style.outlineOffset);
      const ring = { left: box.left - reach, top: box.top - reach, right: box.right + reach, bottom: box.bottom + reach };
      const clipped = [];
      for (let el = input.parentElement; el && el !== document.body; el = el.parentElement) {
        const s = getComputedStyle(el);
        if (s.overflowX === "visible" && s.overflowY === "visible") continue;
        const r = el.getBoundingClientRect();
        const left = r.left + el.clientLeft;
        const top = r.top + el.clientTop;
        const cut = [
          ring.left < left - 0.5 ? "left" : null,
          ring.top < top - 0.5 ? "top" : null,
          ring.right > left + el.clientWidth + 0.5 ? "right" : null,
          ring.bottom > top + el.clientHeight + 0.5 ? "bottom" : null,
        ].filter(Boolean);
        if (cut.length > 0) clipped.push({ el: el.className, cut });
      }
      const fits = ["left", "top", "right", "bottom"].every((side) => Math.abs(box[side] - wrap[side]) <= 1);
      const designRing = style.outlineStyle === "solid" && style.outlineWidth === "2px" && style.outlineOffset === "2px";
      return {
        ok: document.activeElement === input && designRing && fits && clipped.length === 0,
        focused: document.activeElement === input,
        outline: [style.outlineStyle, style.outlineWidth, style.outlineOffset],
        input: [box.left, box.top, box.right, box.bottom].map(Math.round),
        wrap: [wrap.left, wrap.top, wrap.right, wrap.bottom].map(Math.round),
        clipped,
      };
    }),
  );
}

// UPM-507: rename Save is a check icon button named Save. It holds no text
// that could be clipped, and the whole control sits inside the title field.
async function expectSaveWhole(page, label) {
  const save = page.getByRole("button", { name: "Save", exact: true });
  await save.waitFor();
  await until(`${label} Save`, () =>
    save.evaluate((button) => {
      const box = button.getBoundingClientRect();
      const field = document.querySelector("input[aria-label='New chat title']").getBoundingClientRect();
      const inside =
        box.left >= field.left - 0.5 &&
        box.right <= field.right + 0.5 &&
        box.top >= field.top - 0.5 &&
        box.bottom <= field.bottom + 0.5;
      const icon = Boolean(button.querySelector("svg.tabler-icon-check"));
      return {
        ok: button.scrollWidth <= button.clientWidth && inside && button.innerText.trim() === "" && icon,
        scroll: [button.scrollWidth, button.clientWidth],
        button: [box.left, box.top, box.right, box.bottom].map(Math.round),
        field: [field.left, field.top, field.right, field.bottom].map(Math.round),
        text: button.innerText,
        icon,
      };
    }),
  );
}

// UPM-583: the open rename field takes at least this share of the title area.
async function expectRenameWide(page, label, share) {
  await until(`${label} rename width`, () =>
    page.evaluate((min) => {
      const field = document.querySelector("input[aria-label='New chat title']").getBoundingClientRect().width;
      const left = document.querySelector(".chat-thread-header-left").getBoundingClientRect().width;
      return { ok: left > 0 && field >= left * min, field: Math.round(field), left: Math.round(left) };
    }, share),
  );
}

// UPM-507: the rules capped at --chat-container-width, with where to put a probe
// for the ones that show only now and then (a fallback notice, a send error,
// picked files), so every rule is read in its real place.
const cappedRules = [
  [".chat-thread-header", null],
  [".chat-thread > .chat-messages", null],
  [".chat-notices", ".chat-messages"],
  [".chat-send-error", ".chat-composer-wrap"],
  [".chat-attachments-pending", ".chat-composer-wrap"],
  [".chat-composer-wrap > .upmo-composer", null],
];

async function threadWidths(page) {
  return page.evaluate((rules) => {
    const maxWidths = rules.map(([selector, home]) => {
      let el = document.querySelector(selector);
      let probe = null;
      if (!el && home) {
        probe = document.createElement("div");
        probe.className = selector.slice(1);
        document.querySelector(home).append(probe);
        el = probe;
      }
      const value = el ? getComputedStyle(el).maxWidth : "missing";
      probe?.remove();
      return value;
    });
    const header = document.querySelector(".chat-thread-header").getBoundingClientRect().width;
    const thread = document.querySelector(".chat-thread").getBoundingClientRect().width;
    return { maxWidths, header: Math.round(header), thread: Math.round(thread) };
  }, cappedRules);
}

async function openChat(page, name) {
  await page.getByRole("navigation", { name: "Chat list" }).getByRole("button", { name }).click();
  await page.getByRole("heading", { level: 2, name }).waitFor();
}

async function openFreshChatPage(page, firstTitle) {
  await page.goto(new URL("/chat", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 1, name: "Chat" }).waitFor();
  await page.getByRole("heading", { level: 2, name: firstTitle }).waitFor();
}

// UPM-550: opens the detail of the reply that says body with a key, reads its
// lines, and closes it with Escape, which gives focus back to the button.
async function replyDetail(page, body, key) {
  const reply = messageLog(page).locator(".upmo-chat-msg--assistant").filter({ hasText: body });
  const button = reply.getByRole("button", { name: "Reply details" });
  const detail = page.getByRole("dialog", { name: "Reply details" });
  if ((await button.getAttribute("aria-expanded")) !== "false") throw new Error(`UPM-550: the detail of ${body} starts open`);
  await button.focus();
  await page.keyboard.press(key);
  await detail.waitFor();
  const rows = await detail.getByRole("listitem").allInnerTexts();
  await until(`UPM-550 focus enters the detail of ${body}`, async () => ({
    ok: await detail.evaluate((box) => box.contains(document.activeElement)),
  }));
  await page.keyboard.press("Escape");
  await detail.waitFor({ state: "hidden" });
  await until(`UPM-550 Escape returns focus from the detail of ${body}`, async () => ({
    ok: await button.evaluate((el) => el === document.activeElement),
  }));
  return rows;
}

function expectRows(label, rows, want) {
  if (JSON.stringify(rows) !== JSON.stringify(want)) {
    throw new Error(`UPM-550 ${label}: the detail reads ${JSON.stringify(rows)}`);
  }
}

// UPM-550: the title, Share and Delete keep the header's first row, whole and
// inside it, and the meters sit under them.
async function expectHeaderRows(page, label) {
  await until(`${label} header`, () =>
    page.evaluate(() => {
      const header = document.querySelector(".chat-thread-header").getBoundingClientRect();
      const title = document.querySelector(".chat-thread-title").getBoundingClientRect();
      const share = document.querySelector(".chat-share-btn").getBoundingClientRect();
      const remove = document.querySelector(".chat-delete-btn").getBoundingClientRect();
      const meters = document.querySelector(".chat-header-meters")?.getBoundingClientRect();
      if (!meters) return { ok: false, reason: "no meters" };
      const inside = (box) =>
        box.width > 0 &&
        box.left >= header.left - 0.5 &&
        box.right <= header.right + 0.5 &&
        box.top >= header.top - 0.5 &&
        box.bottom <= header.bottom + 0.5;
      const above = [title, share, remove].every((box) => box.bottom <= meters.top + 0.5);
      return {
        ok: [title, share, remove, meters].every(inside) && above && Math.abs(meters.width - header.width) <= 1,
        ...Object.fromEntries(
          Object.entries({ header, title, share, remove, meters }).map(([name, box]) => [
            name,
            [box.left, box.top, box.right, box.bottom].map(Math.round),
          ]),
        ),
      };
    }),
  );
}

const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});

try {
  const context = await browser.newContext({
    viewport,
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();

  // The server offers a passkey once per account, and e2e/passkeys.mjs has
  // used that offer. Sign in through the form as it does, and mark the offer
  // as due in the browser's copy of the response. The request itself is real,
  // so the server still sees a same-origin browser sign-in. The page shows no
  // offer to a person who holds a passkey, and ada keeps hers for later step
  // up, so the browser alone reads an empty passkey list.
  await page.addInitScript(() => {
    const send = window.fetch.bind(window);
    window.fetch = async (input, init) => {
      const target = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
      if (method === "GET" && new URL(target, window.location.href).pathname === "/api/passkeys") {
        return new Response("[]", { status: 200, headers: { "Content-Type": "application/json" } });
      }
      const response = await send(input, init);
      if (!response.ok || !target.includes("/api/sign-in/password")) return response;
      const body = await response.clone().json();
      return new Response(JSON.stringify({ ...body, offer_passkey: true }), {
        status: response.status,
        headers: response.headers,
      });
    };
  });

  await page.goto(new URL("/login", url).href, { waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByLabel("Email").fill(email);
  await page.getByLabel("Password", { exact: true }).fill(password);
  await page.getByRole("button", { name: "Log in", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "Home" }).waitFor({ timeout: 15_000 });
  const offer = page.getByRole("region", { name: "Add a passkey for next time" });
  await offer.waitFor();
  // Only the page's copy is empty: the brain still holds ada's passkey.
  const stored = await page.request.get(new URL("/api/passkeys", url).href);
  const storedList = stored.ok() ? await stored.json() : null;
  if (!Array.isArray(storedList) || storedList.length === 0) {
    throw new Error(`UPM-499: the brain lists no passkey for ada, ${stored.status()} ${JSON.stringify(storedList)}`);
  }

  // Client-side navigation keeps the offer, which lives in page memory.
  await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Chat" }).click();
  await page.getByRole("heading", { level: 1, name: "Chat" }).waitFor();
  await offer.waitFor();
  await expectComposerOnScreen(page, "with the passkey offer");

  // The seeded chat opens first: its lines carry their roles, and the
  // assistant line its model, tokens and cost.
  await messageLog(page).getByText(closeTitle, { exact: true }).waitFor();
  await messageLog(page).getByText("Start with the supplier statements, then reconcile the ledger.").waitFor();
  await messageLog(page).getByText("claude-opus-5-5 · 412 tokens · US$0.0031").waitFor();
  const roles = await messageLog(page).evaluate((log) => ({
    user: log.querySelectorAll(".upmo-chat-msg--user").length,
    assistant: log.querySelectorAll(".upmo-chat-msg--assistant").length,
  }));
  if (roles.user !== 1 || roles.assistant !== 1) {
    throw new Error(`UPM-201: the seeded chat shows the wrong roles, ${JSON.stringify(roles)}`);
  }

  // A long history stays in the thread: the composer keeps its place, the
  // thread follows the newest message, and the page and main do not scroll.
  for (let n = 1; n <= 12; n += 1) {
    await send(page, `History message ${n}`);
  }
  await expectComposerOnScreen(page, "UPM-196 with a long history");
  await expectThreadAtNewest(page, "UPM-196 with a long history");
  await expectLastMessageClear(page, "with a long history");

  // A reader who scrolled up gets "Jump to newest", and sending returns to the
  // newest message.
  await messageLog(page).evaluate((log) => {
    log.scrollTop = 0;
  });
  await page.getByRole("button", { name: "Jump to newest" }).waitFor();
  await send(page, "Back at the newest");
  await expectThreadAtNewest(page, "UPM-196 after sending from further up");
  await expectLastMessageClear(page, "after sending from further up");
  await page.getByRole("button", { name: "Jump to newest" }).waitFor({ state: "hidden" });

  // Phone landscape with the offer showing: the page keeps its floor and main
  // scrolls to the composer.
  await page.setViewportSize({ width: 700, height: 340 });
  await expectComposerReachable(page, "700x340 with the passkey offer and a long history");

  // A 12 line draft grows the composer, which then has to stay reachable.
  // 340px cannot show a composer that tall under the top bar, so use 520px,
  // where it shows whole after scrolling.
  const draft = page.getByRole("textbox", { name: "Message" });
  await page.setViewportSize({ width: 700, height: 520 });
  await draft.fill(Array.from({ length: 12 }, (_, i) => `Line ${i + 1}`).join("\n"));
  await expectComposerReachable(page, "700x520 with a 12 line draft");
  await draft.fill("");
  await page.setViewportSize(viewport);
  await expectComposerOnScreen(page, "back at 1280x900 with the passkey offer");

  await offer.getByRole("button", { name: "Not now" }).click();
  await offer.waitFor({ state: "hidden" });
  await expectComposerOnScreen(page, "after dismissing the passkey offer");

  // The inset matches another route's, wide and narrow. A full load keeps the
  // session cookie; the passkey offer is gone by now and plays no part.
  await expectChatInsetMatchesTasks(page, "1280x900 inset");
  await page.setViewportSize({ width: 600, height: 900 });
  await expectChatInsetMatchesTasks(page, "600x900 inset");
  await page.setViewportSize(viewport);

  // Chats come from the brain. The list shows the seeded set, newest first,
  // each with the preview of its newest line, and the empty one with none.
  await openFreshChatPage(page, closeTitle);
  const list = page.getByRole("navigation", { name: "Chat list" });
  const items = list.locator(".chat-list-scroll ul li button");
  // The list renders as it loads; read it once all three chats are in.
  await items.nth(2).waitFor();
  const titles = await items.allInnerTexts();
  if (titles.length !== 3 || !titles[0].includes(closeTitle) || !titles[1].includes(pricesTitle) || !titles[2].includes("New chat")) {
    throw new Error(`UPM-201: the seeded chats are not listed newest first, ${JSON.stringify(titles)}`);
  }
  // The first chat is the one this script sent lines to above. The gateway runs
  // in this stack, so each line got a failed reply (no route "chat", no text),
  // and the preview is the newest line's text: none. The reply lands after its
  // line, so wait for it. The second chat keeps what was seeded.
  const { tips } = await until("UPM-201 first chat preview", async () => {
    const found = await items.evaluateAll((buttons) => buttons.map((button) => button.getAttribute("title")));
    return { ok: found[0] === null, tips: found };
  });
  if (tips[1] !== "Prices are stable to the year end; lead times are the open question.") {
    throw new Error(`UPM-201: the second chat shows the wrong preview, ${JSON.stringify(tips[1])}`);
  }
  if (tips[2] !== null) {
    throw new Error(`UPM-201: an empty chat shows a preview, ${JSON.stringify(tips[2])}`);
  }

  // UPM-550 1.b: a reply stored before the detail was kept has its exact cost,
  // no breakdown and no context, the same after a reload.
  const legacyBody = "Start with the supplier statements, then reconcile the ledger.";
  const legacyRows = ["Token breakdown unavailable", "Cost: US$0.0031", "State: Exact", "Price source: Legacy price"];
  await messageLog(page).getByText("claude-opus-5-5 · 412 tokens · US$0.0031").waitFor();
  expectRows("1.b", await replyDetail(page, legacyBody, "Enter"), legacyRows);
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await messageLog(page).getByText("claude-opus-5-5 · 412 tokens · US$0.0031").waitFor();
  expectRows("1.b after a reload", await replyDetail(page, legacyBody, "Space"), legacyRows);
  if ((await page.getByText(/^Context:/).count()) !== 0) {
    throw new Error("UPM-550 3.b: a chat with no known context shows a context meter");
  }

  // Another chat shows its own lines, and keeps the layout guarantees. Its
  // assistant line has no cost, which reads Unknown and never zero.
  const probes = [];
  await context.route("https://probe.invalid/**", (route) => {
    probes.push(route.request().url());
    return route.abort();
  });
  const tabs = context.pages().length;
  await openChat(page, pricesTitle);
  await messageLog(page).getByText("Prices are stable to the year end; lead times are the open question.").waitFor();
  await messageLog(page).getByText("llama3.3:70b · 58 tokens · Unknown").waitFor();
  const pricesText = await messageLog(page).innerText();
  if (/\$0\.00(?!\d)/.test(pricesText)) {
    throw new Error(`UPM-201: a cost shows as zero, ${JSON.stringify(pricesText)}`);
  }
  expectRows("1.c", await replyDetail(page, "Prices are stable to the year end", "Enter"), [
    "Token breakdown unavailable",
    "Cost: Unknown",
    "State: Unknown",
  ]);
  await expectComposerOnScreen(page, "UPM-201 after opening another chat");

  // UPM-317 reply activity and sources
  const pricesReply = messageLog(page).locator(".upmo-chat-msg--assistant").filter({ hasText: "I read the price lists first." });
  const activity = pricesReply.locator(".chat-tool-row");
  const toggle = activity.getByRole("button");
  for (const text of ["List", "limit=2", "Done"]) {
    await toggle.getByText(text, { exact: true }).waitFor();
  }
  // UPM-583: the status icon names itself on hover.
  await activity.locator(".chat-tool-status").hover();
  await page.getByRole("tooltip", { name: "Done", exact: true }).waitFor();
  if ((await toggle.getAttribute("aria-expanded")) !== "false" || (await activity.textContent()).includes("Two tasks")) {
    throw new Error("UPM-317 activity starts open");
  }
  await toggle.press("Enter");
  await activity.getByText("read list_tasks(limit=2)", { exact: true }).waitFor();
  await activity.getByText("Two tasks", { exact: true }).waitFor();
  await pricesReply.getByText("[unsourced]", { exact: true }).waitFor();
  await pricesReply.getByText(/pixel/).waitFor();
  const item = pricesReply.getByRole("listitem").filter({ hasText: /^Price list · Revision 2 · Chunk 0$/ });
  await item.waitFor();
  const fragment = "#" + (await item.getAttribute("id"));
  await pricesReply.getByRole("link", { name: "[1]", exact: true }).press("Enter");
  await until("UPM-317 source fragment", async () => ({ ok: new URL(page.url()).hash === fragment && await item.isVisible() }));
  if (probes.length || context.pages().length !== tabs || await page.evaluate(() => document.documentElement.scrollWidth > innerWidth)) {
    throw new Error(`UPM-317 remote loads, new tab or overflow: ${JSON.stringify(probes)}`);
  }

  // A new chat is created with a POST, takes the line, names itself from it
  // and moves to the top of the list, and the stored line survives a reload.
  await list.getByRole("button", { name: "New chat", exact: true }).click();
  await page.getByRole("heading", { level: 2, name: "New chat" }).waitFor();
  await page.getByText("Write a message to start this chat.").waitFor();
  await send(page, "Plan the offsite");
  await page.getByRole("heading", { level: 2, name: "Plan the offsite" }).waitFor();
  const first = list.getByRole("button").filter({ hasText: /\d\d:\d\d$/ }).first();
  const firstText = await first.innerText();
  if (!firstText.includes("Plan the offsite") || (await first.getAttribute("aria-current")) !== "page") {
    throw new Error(`UPM-201: the new chat is not first in the list, ${JSON.stringify(firstText)}`);
  }
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 2, name: "Plan the offsite" }).waitFor();
  await messageLog(page).getByText("Plan the offsite", { exact: true }).waitFor();
  await expectComposerOnScreen(page, "UPM-201 after a new chat's line");

  // Server search: "lead times" appears only in the assistant line of the
  // supplier-prices chat, so the sidebar button returns for the query.
  const searchBox = () => page.getByRole("textbox", { name: "Search chats" });
  await searchBox().click();
  await expectSearchRing(page, "UPM-507 at 1280x900");
  await searchBox().fill("lead times");
  await until("UPM-320 search returns the body-matched chat", async () => {
    const found = await list.getByRole("button", { name: "Summarize the supplier prices" }).count();
    return { ok: found > 0 };
  });
  await searchBox().fill("");
  await list.getByRole("button", { name: "Plan the offsite" }).click();
  await page.getByRole("heading", { level: 2, name: "Plan the offsite" }).waitFor();

  // Rename through the thread header: the heading and the sidebar show the new title.
  // UPM-583: the pencil names itself on hover, and Enter in the title field saves.
  await page.getByRole("button", { name: "Rename chat" }).hover();
  await page.getByRole("tooltip", { name: "Rename", exact: true }).waitFor();
  await page.getByRole("button", { name: "Rename chat" }).click();
  await page.getByRole("textbox", { name: "New chat title" }).fill("Q4 Offsite Draft");
  await page.getByRole("textbox", { name: "New chat title" }).press("Enter");
  await page.getByRole("heading", { level: 2, name: "Q4 Offsite Draft" }).waitFor();
  await page.getByRole("button", { name: "Rename chat" }).click();
  await page.getByRole("textbox", { name: "New chat title" }).fill("Q4 Offsite Plan");
  await expectSaveWhole(page, "UPM-507 at 1280x900");
  await expectRenameWide(page, "UPM-583 at 1280x900", 0.6);
  await page.getByRole("button", { name: "Save" }).click();
  await toast(page, "Chat renamed.");
  await page.getByRole("heading", { level: 2, name: "Q4 Offsite Plan" }).waitFor();
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 2, name: "Q4 Offsite Plan" }).waitFor();
  if ((await list.getByRole("button", { name: "Q4 Offsite Plan" }).count()) === 0) {
    throw new Error("UPM-320: the renamed chat is not in the sidebar after reload");
  }

  // Delete through the thread header with a confirmation, and the chat stays gone after a reload.
  await page.getByRole("button", { name: "Delete chat" }).click();
  await page.getByRole("button", { name: "Confirm delete chat" }).click();
  await toast(page, "Chat deleted.");
  await until("UPM-320 the deleted chat leaves the sidebar", async () => {
    const gone = (await page.getByRole("button", { name: "Q4 Offsite Plan" }).count()) === 0;
    return { ok: gone };
  });
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await until("UPM-320 the deleted chat stays gone", async () => {
    const gone = (await page.getByRole("button", { name: "Q4 Offsite Plan" }).count()) === 0;
    return { ok: gone };
  });

  // UPM-507: with the list open the thread is capped at 880px. Collapsed, every
  // capped part uses the full thread width; shown again, the cap is back.
  const capped = (w) => w.maxWidths.every((value) => value === "880px");
  await until("UPM-507 open list caps the thread", async () => {
    const w = await threadWidths(page);
    return { ok: capped(w), ...w };
  });
  await page.getByRole("button", { name: "Collapse sidebar" }).click();
  await until("UPM-507 collapsed list frees the thread", async () => {
    const w = await threadWidths(page);
    return { ok: w.maxWidths.every((value) => value === "none") && Math.abs(w.header - w.thread) <= 1, ...w };
  });
  await page.getByRole("button", { name: "Show chats" }).click();
  await until("UPM-507 shown list caps the thread again", async () => {
    const w = await threadWidths(page);
    return { ok: capped(w), ...w };
  });

  // Phone width: the list is a drawer that starts shut, opens from the thread
  // header, and shuts again once a chat is picked.
  await page.setViewportSize({ width: 390, height: 800 });
  await openFreshChatPage(page, closeTitle);
  await until("UPM-201 drawer starts shut", async () => {
    const d = await drawer(page);
    return { ok: drawerShut(d), ...d };
  });
  const phoneHeader = await page.evaluate(() => getComputedStyle(document.querySelector(".chat-thread-header")).maxWidth);
  if (phoneHeader !== "none") {
    throw new Error(`UPM-507: at 390x800 with the list shut the thread header max-width is ${phoneHeader}`);
  }
  await expectNoSideScroll(page, "UPM-201 at 390x800");
  await expectComposerOnScreen(page, "UPM-201 at 390x800");
  await page.getByRole("button", { name: "Show chats" }).click();
  await until("UPM-201 drawer opens", async () => {
    const d = await drawer(page);
    return { ok: drawerOpen(d), ...d };
  });
  await expectSearchRing(page, "UPM-507 at 390x800");
  await openChat(page, pricesTitle);
  await until("UPM-201 drawer shuts after a pick", async () => {
    const d = await drawer(page);
    return { ok: drawerShut(d), ...d };
  });
  await page.getByRole("button", { name: "Rename chat" }).click();
  await expectSaveWhole(page, "UPM-507 at 390x800");
  await page.setViewportSize({ width: 375, height: 800 });
  await expectRenameWide(page, "UPM-583 at 375x800", 0.8);
  await expectSaveWhole(page, "UPM-583 at 375x800");
  await expectNoSideScroll(page, "UPM-583 at 375x800");
  await page.setViewportSize({ width: 390, height: 800 });
  await page.getByRole("button", { name: "Save" }).click();
  await page.getByRole("textbox", { name: "New chat title" }).waitFor({ state: "hidden" });
  await page.getByRole("heading", { level: 2, name: pricesTitle }).waitFor();
  await messageLog(page).getByText("llama3.3:70b · 58 tokens · Unknown").waitFor();
  await send(page, "Asked on a phone");
  await expectComposerOnScreen(page, "UPM-201 at 390x800 after a line");
  await expectNoSideScroll(page, "UPM-201 at 390x800 after a line");

  // UPM-550 3.c: with the context and the limit meter both showing, nothing
  // scrolls sideways and the header holds its two rows at every width. A limit
  // of 0 is reached with nothing spent.
  const me = await (await page.request.get(new URL("/api/session", url).href)).json();
  const setPersonLimit = async (amount) => {
    const put = await page.request.put(new URL("/api/usage/limits", url).href, {
      data: { kind: "person", subject_id: me.user_id, amount_micro_usd: amount },
    });
    if (!put.ok()) throw new Error(`UPM-550: setting the person limit answered ${put.status()}`);
  };
  try {
    await setPersonLimit(0);
    await openFreshChatPage(page, pricesTitle);
    for (const size of [{ width: 390, height: 800 }, { width: 700, height: 900 }, viewport]) {
      const label = `UPM-550 at ${size.width}x${size.height}`;
      await page.setViewportSize(size);
      await page.getByText("Context: 41,000 / 200,000 (20%)", { exact: true }).waitFor();
      await page.getByText("Monthly limit reached", { exact: true }).waitFor();
      await expectHeaderRows(page, label);
      await expectNoSideScroll(page, label);
      await expectComposerOnScreen(page, label);
      const maxWidth = await page.evaluate(() => getComputedStyle(document.querySelector(".chat-thread-header")).maxWidth);
      if (size.width === 390 && maxWidth !== "none") {
        throw new Error(`${label}: the thread header max-width is ${maxWidth}`);
      }
    }
  } finally {
    await setPersonLimit(null);
  }
  await page.setViewportSize(viewport);

  // UPM-318: attach an in-memory .md file via the composer file input, send,
  // and verify the attachment badge renders and persists across reload.
  await openFreshChatPage(page, pricesTitle);
  await page.locator('input[type="file"][aria-label="Attach files"]').setInputFiles({
    name: "notes.md",
    mimeType: "text/markdown",
    buffer: Buffer.from("Close checklist item 1"),
  });
  await page.getByRole("list", { name: "Selected attachments" }).getByText("notes.md", { exact: true }).waitFor();
  await send(page, "Review attached notes");
  await messageLog(page).getByText("notes.md", { exact: true }).waitFor();
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await page.getByRole("heading", { level: 2, name: pricesTitle }).waitFor();
  await messageLog(page).getByText("Review attached notes", { exact: true }).waitFor();
  await messageLog(page).getByText("notes.md", { exact: true }).waitFor();

  // UPM-573: image metadata survives a reload and serves a preview through the
  // protected chat image route.
  await page.locator('input[type="file"][aria-label="Attach files"]').setInputFiles({
    name: "photo.png",
    mimeType: "image/png",
    buffer: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVQIHWP4z8DwHwAFgAI/ScL7sAAAAABJRU5ErkJggg==", "base64"),
  });
  await page.getByRole("list", { name: "Selected attachments" }).getByText("photo.png", { exact: true }).waitFor();
  await send(page, "Review attached image");
  const imagePreview = messageLog(page).getByRole("img", { name: "photo.png" });
  const previewLoads = async () => {
    const naturalWidth = await imagePreview.evaluate((image) => image.naturalWidth);
    return { ok: naturalWidth > 0, naturalWidth };
  };
  await until("UPM-573 image preview", previewLoads);
  await page.reload({ waitUntil: "domcontentloaded", timeout: 30_000 });
  await until("UPM-573 image preview after a reload", previewLoads);

  // UPM-472: with no chats at all, typing is enough. Send is open, and pressing
  // it starts a chat that takes the line, without a click on New chat. Last in
  // the flow, because it removes the person's chats.
  await openFreshChatPage(page, pricesTitle);
  const loneItems = page.getByRole("navigation", { name: "Chat list" }).locator(".chat-list-item");
  while ((await loneItems.count()) > 0) {
    const before = await loneItems.count();
    await page.getByRole("button", { name: "Delete chat" }).click();
    await page.getByRole("button", { name: "Confirm delete chat" }).click();
    await until("UPM-472 a deleted chat leaves the list", async () => {
      const now = await loneItems.count();
      return { ok: now < before, now, before };
    });
  }
  await page.getByText("No chats yet.").waitFor();
  const lone = "Hello with no chat open";
  await page.getByRole("textbox", { name: "Message" }).fill(lone);
  if ((await page.getByRole("button", { name: "Send", exact: true }).getAttribute("aria-disabled")) === "true") {
    throw new Error("UPM-472: Send is disabled with no chat open");
  }
  await page.getByRole("button", { name: "Send", exact: true }).click();
  await page.getByRole("heading", { level: 2, name: lone }).waitFor();
  await messageLog(page).getByText(lone, { exact: true }).waitFor();
  await until("UPM-472 exactly one chat was made", async () => {
    const titles = await loneItems.allInnerTexts();
    return { ok: titles.length === 1 && titles[0].includes(lone), titles };
  });

  console.log("chat check passed");
} finally {
  await browser.close();
}
