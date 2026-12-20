// The three sample tasks the artifact flows open, and their files, answered by
// Playwright routes in the brain's wire shapes. The brain has no artifacts for
// these tasks and the web ships no sample data, so the flows bring their own.
// GET /api/session and every other /api call stay on the real brain.

// A 48 by 24 PNG of four green bands.
const bandsPng = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAADAAAAAYCAIAAAAzn+mLAAAAPUlEQVR42mMQqEghiDQWVBBEUft6CKIFd1YRRAyjDhp10KiDRh006qBRB406aNRBow4addCog0YdNLIcBADVBbUbXlqBdgAAAABJRU5ErkJggg==",
  "base64",
);

// The 22 bytes of an empty ZIP archive.
const emptyZip = Buffer.from("UEsFBgAAAAAAAAAAAAAAAAAAAAAAAA==", "base64");

const digestMarkdown = `## October invoices over threshold

Three of 31 invoices are over **€1,000**. Total spend this month is **€18,420**.

- Hetzner: €2,140, due 24 Oct
- Vercel: €1,310, due 28 Oct
- Acme Design: €1,050, due 31 Oct

See the [finance policy](https://example.com/finance-policy) for the threshold.

Draft. Upmo sends it to finance after approval.`;

const invoicesCsv = `Vendor,Amount,Due
Hetzner,"€2,140.00",24 Oct
Vercel,"€1,310.00",28 Oct
Acme Design,"€1,050.00",31 Oct
GitHub,€420.00,1 Nov
Linear,€192.00,3 Nov`;

const digestHtml = `<!doctype html>
<html>
  <body>
    <h1>Finance digest</h1>
    <p>Three invoices are over the threshold.</p>
    <script>document.title = "changed";</script>
  </body>
</html>`;

const reconcileScript = `def over_threshold(invoices, limit=1000):
    """Return the invoices above the limit, largest first."""
    flagged = [item for item in invoices if item["amount"] > limit]
    return sorted(flagged, key=lambda item: item["amount"], reverse=True)
`;

const runNotes = `Run 14
Fetched 31 invoices from the finance mailbox.
Matched 28 to a contract.
3 are over the threshold.`;

const triageChanges = [
  {
    path: "triage.py",
    before: `def route(message):
    if message.sender.startswith("billing@"):
        return "finance"
    return "review"
`,
    after: `def route(message):
    if message.sender.startswith("billing@"):
        return "finance"
    if message.subject.lower().startswith("receipt"):
        return "receipts"
    return "review"
`,
  },
  {
    path: "rules/invoices.yaml",
    before: `match:
  from: billing@
action: forward
to: finance
`,
    after: `match:
  from: billing@
action: forward
to: finance
label: invoice
`,
  },
  {
    path: "rules/receipts.yaml",
    before: null,
    after: `match:
  subject: receipt
action: file
to: receipts
`,
  },
  {
    path: "rules/legacy.yaml",
    before: `match:
  from: accounts@
action: forward
to: finance
`,
    after: null,
  },
];

function lines(text) {
  return text === "" ? [] : text.replace(/\n$/, "").split("\n");
}

// The patch a diff downloads as: one hunk per file that removes the old lines and adds the new ones.
function patchOf(files) {
  return files
    .map((file) => {
      const before = lines(file.before ?? "");
      const after = lines(file.after ?? "");
      return [
        `--- ${file.before === null ? "/dev/null" : `a/${file.path}`}`,
        `+++ ${file.after === null ? "/dev/null" : `b/${file.path}`}`,
        `@@ -${before.length === 0 ? 0 : 1},${before.length} +${after.length === 0 ? 0 : 1},${after.length} @@`,
        ...before.map((line) => `-${line}`),
        ...after.map((line) => `+${line}`),
      ].join("\n");
    })
    .join("\n")
    .concat("\n");
}

// One file: its listing, its bytes, and for a diff its changed files. A missing
// file is listed but its content is gone, so every read of it is a 404.
function file(id, name, kind, mime, created_at, body, extra = {}) {
  const bytes = typeof body === "string" ? Buffer.from(body, "utf8") : body;
  return { id, name, kind, mime, size: bytes.length, created_at, bytes, ...extra };
}

const artifactsByTask = {
  "aster-digest": [
    file("digest-draft", "digest-draft.md", "markdown", "text/markdown", "2026-11-05T08:03:00.000Z", digestMarkdown),
    file("invoices-oct", "invoices-oct.csv", "csv", "text/csv", "2026-11-05T08:01:00.000Z", invoicesCsv),
    file("spend-chart", "spend-chart.png", "image", "image/png", "2026-11-05T08:02:00.000Z", bandsPng),
    file("digest-preview", "digest-preview.html", "html", "text/html", "2026-11-05T08:03:30.000Z", digestHtml),
    file("over-threshold", "over_threshold.py", "code", "text/x-python", "2026-11-05T08:02:30.000Z", reconcileScript),
    file("run-notes", "run-notes.txt", "text", "text/plain", "2026-11-05T08:00:30.000Z", runNotes),
    file("digest-pdf", "digest.pdf", "pdf", "application/pdf", "2026-11-05T08:03:40.000Z", "%PDF-1.4\n%%EOF\n"),
    file("invoice-bundle", "invoice-bundle.zip", "binary", "application/zip", "2026-11-05T08:01:30.000Z", emptyZip),
  ],
  "aster-mail": [
    file(
      "triage-notes",
      "triage-notes.md",
      "markdown",
      "text/markdown",
      "2026-11-05T08:16:00.000Z",
      "## Morning Mail Triage\n\n- 24 messages checked\n- 3 invoices forwarded to finance\n- 2 tickets escalated to tier 2",
    ),
    file("triage-changes", "triage-rules.patch", "diff", "text/x-diff", "2026-11-05T08:17:00.000Z", patchOf(triageChanges), {
      diff: triageChanges,
    }),
    { ...file("rules-export", "rules-export.json", "code", "application/json", "2026-11-05T08:18:00.000Z", ""), size: 2048, missing: true },
  ],
  // Weekly close made nothing.
  "aster-failed": [],
};

// summaryJSON in internal/tasks/adapters/http/view.go.
function summary(id, title, status, phase) {
  return {
    id,
    title,
    status,
    phase,
    spent_micro_usd: 0,
    budget_micro_usd: 0,
    updated_at: "2026-11-05T08:20:00Z",
    runner_owned: false,
    agent_id: null,
    run_state: null,
    can_control: false,
    can_edit: false,
  };
}

// aster-done is File the receipts, which the flows do not open.
const tasks = [
  summary("aster-digest", "Daily finance digest", "Needs approval", "Planning"),
  summary("aster-mail", "Mail triage", "Working", "Preparing"),
  summary("aster-failed", "Weekly close", "Failed", "Verifying"),
];

// taskViewJSON: the summary plus what GET /api/tasks/{id} adds.
function view(task) {
  return { ...task, pause_reason: null, result: "", detail: "", subtasks: [], events: [] };
}

const noStore = { "x-content-type-options": "nosniff", "cache-control": "no-store" };

function json(body, status = 200, headers = {}) {
  return { status, headers: { "content-type": "application/json", ...headers }, body: JSON.stringify(body) };
}

const missing = () => json({ error: "no such artifact" }, 404);

// The headers artifacts.Serve sets (internal/artifacts/serve.go): images, PDF,
// plain text and CSV show in place; HTML is plain bytes; everything else is an attachment.
const inline = new Set(["image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf", "text/plain", "text/csv"]);
const markup = new Set(["text/html", "application/xhtml+xml", "image/svg+xml"]);

function download(item) {
  let type = item.mime.split(";")[0].trim().toLowerCase();
  let disposition = "attachment";
  if (markup.has(type)) type = "application/octet-stream";
  else if (inline.has(type)) disposition = "inline";
  return {
    status: 200,
    headers: { "content-type": type, "content-disposition": `${disposition}; filename="${item.name}"`, ...noStore },
    body: item.bytes,
  };
}

function listing(item) {
  const { id, name, kind, mime, size, created_at } = item;
  return { id, name, kind, mime, size, created_at };
}

const allFiles = Object.values(artifactsByTask).flat();

// The answer for one GET, or null when the real brain should answer it.
function answer(path) {
  if (path === "/api/tasks") return json(tasks);
  const task = /^\/api\/tasks\/([^/]+)(\/artifacts)?$/.exec(path);
  if (task) {
    const id = decodeURIComponent(task[1]);
    const found = tasks.find((item) => item.id === id);
    if (!found) return null;
    if (!task[2]) return json(view(found));
    // The contract lists oldest first.
    return json([...artifactsByTask[id]].sort((a, b) => a.created_at.localeCompare(b.created_at)).map(listing));
  }
  const artifact = /^\/api\/artifacts\/([^/]+)(?:\/(text|diff|download))?$/.exec(path);
  if (!artifact) return null;
  const item = allFiles.find((entry) => entry.id === decodeURIComponent(artifact[1]));
  if (!item) return null;
  if (item.missing) return missing();
  if (artifact[2] === "text") {
    return { status: 200, headers: { "content-type": "text/plain; charset=utf-8", ...noStore }, body: item.bytes };
  }
  if (artifact[2] === "diff") {
    return item.diff ? json({ files: item.diff }, 200, noStore) : json({ error: "artifact is not a diff" }, 415);
  }
  return download(item);
}

/** Answers the sample tasks and artifacts on `context`; every other request goes to the brain. */
export async function routeSampleArtifacts(context) {
  await context.route(/\/api\/(tasks|artifacts)(\/|$)/, async (route) => {
    const request = route.request();
    const sent = request.method() === "GET" ? answer(new URL(request.url()).pathname) : null;
    if (sent) await route.fulfill(sent);
    else await route.continue();
  });
}
