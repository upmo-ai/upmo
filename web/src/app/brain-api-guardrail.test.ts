import { afterEach, expect, it, vi } from "vitest";

import { BrainError } from "./api";
import { createBrainApi } from "./brain-api";

// The members with no brain route yet. Each refuses with 501; nothing answers from sample data.
const notAvailable = [
  "connectors.list",
  "connectors.put",
  "connectors.remove",
  "connectors.rules.get",
  "connectors.rules.put",
  "connectors.test",
  "me.viewAs",
  "members.invite",
  "members.remove",
  "members.setRole",
  "passkeys.add",
  "passkeys.list",
  "passkeys.remove",
  "passkeys.rename",
  "password.change",
  "password.remove",
  "password.set",
  "tokens.create",
  "tokens.list",
  "tokens.revoke",
  "updateWorkspace",
];

type Fn = (...args: unknown[]) => unknown;

/** Every function member of the client by its dotted path, nested groups included. */
function members(value: object, prefix = ""): [string, Fn, object][] {
  return Object.entries(value).flatMap(([key, member]): [string, Fn, object][] => {
    const path = `${prefix}${key}`;
    if (typeof member === "function") return [[path, member as Fn, value]];
    if (member && typeof member === "object") return members(member as object, `${path}.`);
    return [];
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
  localStorage.clear();
});

it("UPM-498 the brain client asks the brain for everything, or refuses", async () => {
  const fetcher = vi.fn<typeof fetch>(async () => {
    throw new TypeError("Failed to fetch");
  });
  vi.stubGlobal("fetch", fetcher);
  const api = createBrainApi();

  const refused: string[] = [];
  const silent: string[] = [];
  const outside: string[] = [];
  let download: unknown;
  for (const [path, fn, owner] of members(api)) {
    if (path === "artifacts.downloadUrl") {
      download = fn.call(owner, "a1");
      continue;
    }
    const before = fetcher.mock.calls.length;
    let rejected: unknown;
    let didReject = false;
    try {
      await fn.call(owner);
    } catch (cause) {
      didReject = true;
      rejected = cause;
    }
    const asked = fetcher.mock.calls.slice(before).map(([input]) => String(input));
    for (const url of asked) if (!url.startsWith("/api/")) outside.push(`${path} ${url}`);
    if (rejected instanceof BrainError && rejected.status === 501) {
      // A refusal never asks the brain, and says why.
      refused.push(`${path} ${asked.length} ${rejected.error}`);
    } else if (!didReject && asked.length === 0) {
      silent.push(path);
    }
  }

  expect(download).toBe("/api/artifacts/a1/download");
  expect(refused.sort()).toEqual(notAvailable.map((path) => `${path} 0 not available`).sort());
  // Local state only: the offer is dismissed in this browser.
  expect(silent).toEqual(["me.dismissPasskeyOffer"]);
  expect(outside).toEqual([]);
  expect(fetcher).toHaveBeenCalled();
});
