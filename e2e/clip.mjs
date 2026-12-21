import { createRequire } from "node:module";
import { bootstrapEmail, signInWithPassword, storagePath } from "./session.mjs";

// The official image ships browsers, not the npm package. e2e/run.sh installs
// playwright@1.61.1 here. NODE_PATH does not apply to ESM imports.
const require = createRequire("/opt/playwright/package.json");
const { chromium } = require("playwright");

const url = process.env.WEB_URL;
if (!url) {
  throw new Error("WEB_URL is not set");
}

// The flow acts as Pounce: it waits for the page's clip-ready message and
// posts the clip on the page's own window with page.evaluate. The folder is
// made through the Knowledge screens, and the clip URL is unique per run
// because a clip URL belongs to one folder.
const stamp = Date.now();
const folderName = `E2E clips ${stamp}`;
const clip = {
  url: `https://example.com/e2e-clip-${stamp}`,
  title: `E2E clip ${stamp}`,
  markdown: "# Clipped page\n\nPounce sent this text.",
};
const browser = await chromium.launch({
  args: ["--no-sandbox", "--disable-dev-shm-usage"],
});

// Resolves with the first upmo message of this type the page posts to itself.
function upmoMessage(page, type) {
  return page.evaluate(
    (want) =>
      new Promise((resolve) => {
        window.addEventListener("message", (event) => {
          if (event.source === window && event.data?.source === "upmo" && event.data?.type === want) {
            resolve(event.data);
          }
        });
      }),
    type,
  );
}

try {
  const context = await browser.newContext({
    storageState: storagePath,
    viewport: { width: 1280, height: 900 },
    colorScheme: "light",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  await signInWithPassword(page, url);

  await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Knowledge", exact: true }).click();
  await page.getByRole("heading", { level: 1, name: "Knowledge" }).waitFor();
  await page.getByRole("button", { name: "New folder" }).click();
  const naming = page.getByRole("dialog", { name: "New folder" });
  await naming.getByRole("textbox", { name: "Folder name" }).fill(folderName);
  await naming.getByRole("button", { name: "Create folder" }).click();
  await page.getByRole("heading", { level: 1, name: folderName }).waitFor();

  await page.goto(new URL("/clip", url).href, { waitUntil: "domcontentloaded" });
  await page.getByRole("heading", { level: 1, name: "Clip" }).waitFor();
  await page.getByText("Waiting for Pounce to send a clip.", { exact: true }).waitFor();
  const ready = await upmoMessage(page, "clip-ready");
  if (JSON.stringify(ready) !== JSON.stringify({ source: "upmo", version: 1, type: "clip-ready" })) {
    throw new Error(`UPM-52.1 clip-ready was ${JSON.stringify(ready)}`);
  }
  await page.evaluate(
    (sent) => window.postMessage({ source: "pounce", type: "clip", version: 1, clip: sent }, window.location.origin),
    clip,
  );
  await page.getByRole("heading", { level: 2, name: clip.title }).waitFor();
  await page.getByText(clip.url, { exact: true }).waitFor();

  await page.getByRole("combobox", { name: "Folder", exact: true }).click();
  await page.getByRole("option", { name: folderName, exact: true }).click();
  const savedMessage = upmoMessage(page, "clip-saved");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await page.getByText(`Saved to ${folderName}.`, { exact: true }).waitFor();
  const saved = await savedMessage;
  if (typeof saved.id !== "string" || saved.revision !== 1 || saved.skipped !== false) {
    throw new Error(`UPM-52.1 clip-saved was ${JSON.stringify(saved)}`);
  }

  await page.getByRole("button", { name: "Open folder" }).click();
  await page.getByRole("heading", { level: 1, name: folderName }).waitFor();
  await page.getByRole("row", { name: new RegExp(clip.title) }).waitFor();

  await page.getByRole("button", { name: "Delete folder" }).click();
  await page.getByRole("dialog", { name: `Delete ${folderName}?` }).getByRole("button", { name: "Delete folder" }).click();
  await page.getByRole("heading", { level: 1, name: "Knowledge" }).waitFor();

  // A fresh browser with no session: /clip asks for sign-in and comes back to Clip.
  const fresh = await browser.newContext({ viewport: { width: 1280, height: 900 }, colorScheme: "light" });
  const unsigned = await fresh.newPage();
  await unsigned.goto(new URL("/clip", url).href, { waitUntil: "domcontentloaded" });
  await unsigned.getByLabel("Email").fill(bootstrapEmail);
  await unsigned.getByLabel("Password", { exact: true }).fill("correct horse battery");
  await unsigned.getByRole("button", { name: "Log in", exact: true }).click();
  await unsigned.getByRole("heading", { level: 1, name: "Clip" }).waitFor({ timeout: 15_000 });
  if (new URL(unsigned.url()).pathname !== "/clip") {
    throw new Error(`UPM-52.1 sign-in from /clip landed on ${unsigned.url()}`);
  }

  console.log("clip flow passed");
} finally {
  await browser.close();
}
