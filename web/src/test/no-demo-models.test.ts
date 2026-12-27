import { existsSync, readdirSync, readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { describe, expect, it } from "vitest";

const src = "src";
const fixtures = join(src, "test");

/** Every .ts and .tsx file the production bundle can reach: not a test, not under src/test/. */
function productionFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) {
      if (path !== fixtures) out.push(...productionFiles(path));
    } else if (/\.tsx?$/.test(entry.name) && !/\.test\.tsx?$/.test(entry.name)) {
      out.push(path);
    }
  }
  return out;
}

/** Each line of the production files that matches, as "path:line: text". */
function hits(pattern: RegExp): string[] {
  const out: string[] = [];
  for (const path of productionFiles(src)) {
    readFileSync(path, "utf8")
      .split("\n")
      .forEach((line, index) => {
        if (pattern.test(line)) out.push(`${path}:${index + 1}: ${line.trim()}`);
      });
  }
  return out;
}

/** The relative import specifiers of a file, resolved against its folder. */
function resolvedImports(path: string): string[] {
  const text = readFileSync(path, "utf8");
  const out: string[] = [];
  for (const match of text.matchAll(/(?:\bfrom|\bimport)\s*\(?\s*["']([^"']+)["']/g)) {
    const spec = match[1]!;
    if (spec.startsWith(".")) out.push(join(dirname(path), spec));
  }
  return out;
}

describe("UPM-390 production web code has no demo data", () => {
  it("names no model id", () => {
    expect(hits(/\b(claude-|gpt-|llama|deepseek|mistral-|text-embedding-)/i)).toEqual([]);
  });

  it("holds no demo price or cost", () => {
    // A money field set to a non-zero literal, or a rate table with a cache write price.
    expect(hits(/\b\w*(micro_usd|price|cost)\w*\s*:\s*[1-9]|\bcache_write\s*:\s*[\d.]*[1-9]/i)).toEqual([]);
  });

  it("imports nothing from src/test/ and has no stub mode", () => {
    const fromFixtures = productionFiles(src).flatMap((path) =>
      resolvedImports(path)
        .filter((target) => target === fixtures || target.startsWith(fixtures + "/") || target.endsWith("stub-mode"))
        .map((target) => `${path} -> ${target}`),
    );
    expect(fromFixtures).toEqual([]);
    expect(hits(/\b(createStubApi|stubMode|VITE_UPMO_STUB)\b/)).toEqual([]);
    expect(existsSync(join(src, "app", "stub-mode.ts"))).toBe(false);
  });
});
