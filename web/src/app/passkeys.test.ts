import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { BrainError } from "./api";
import { endThisSession, setPasswordPrompt, StepUpCanceled, withStepUp } from "./passkeys";

describe("endThisSession()", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  const answer = (respond: () => Promise<Response>) => {
    const calls: [string, RequestInit | undefined][] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>(async (input, init) => {
        calls.push([String(input), init]);
        return respond();
      }),
    );
    return calls;
  };

  it.each([204, 401])("resolves when DELETE /api/session answers %i", async (status) => {
    const calls = answer(async () => new Response(null, { status }));
    await expect(endThisSession()).resolves.toBeUndefined();
    expect(calls).toEqual([["/api/session", { method: "DELETE", credentials: "include" }]]);
  });

  it("throws when DELETE /api/session answers 500", async () => {
    answer(async () => Response.json({ error: "session" }, { status: 500 }));
    await expect(endThisSession()).rejects.toThrow("Could not confirm logout (HTTP 500).");
  });

  it("throws when the network fails", async () => {
    const failure = new TypeError("Failed to fetch");
    answer(async () => {
      throw failure;
    });
    await expect(endThisSession()).rejects.toBe(failure);
  });
});

describe("withStepUp()", () => {
  let paths: string[];

  // The brain's step-up routes answer; every request is recorded by path.
  // options and finish are the step-up answers.
  const optionsAnswer = () =>
    new Response(JSON.stringify({ publicKey: { challenge: "c" } }), {
      status: 200,
      headers: { "content-type": "application/json" },
    });
  const stubFetch = (
    finish: () => Response = () => new Response("{}", { status: 200 }),
    options: () => Response = optionsAnswer,
  ) => {
    paths = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>(async (input) => {
        const path = String(input);
        paths.push(path);
        if (path === "/api/passkeys/step-up/options") return options();
        if (path === "/api/passkeys/step-up/finish") return finish();
        return new Response("{}", { status: 200 });
      }),
    );
  };

  const stubPrompt = (answer: () => Promise<unknown>) => {
    const get = vi.fn<() => Promise<unknown>>(answer);
    vi.stubGlobal("navigator", { credentials: { get } });
    return get;
  };

  // Two changes that each answer 403 "sign in again" the first time they run.
  const staleChanges = () => {
    const runs = { first: 0, second: 0 };
    const change = (name: "first" | "second") =>
      withStepUp(async () => {
        runs[name] += 1;
        if (runs[name] === 1) throw new BrainError(403, "sign in again");
        return name;
      });
    return { runs, change };
  };

  beforeEach(() => {
    vi.stubGlobal("window", {
      location: { hostname: "localhost" },
      PublicKeyCredential: {
        parseCreationOptionsFromJSON: (options: unknown) => options,
        parseRequestOptionsFromJSON: (options: unknown) => options,
      },
    });
    stubFetch();
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    setPasswordPrompt(null);
  });

  it("on a stale session asks for the passkey once and returns the retried result", async () => {
    const get = stubPrompt(async () => ({ toJSON: () => ({ id: "cred-1" }) }));
    let runs = 0;
    const result = await withStepUp(async () => {
      runs += 1;
      if (runs === 1) throw new BrainError(403, "sign in again");
      return "saved";
    });
    expect(result).toBe("saved");
    expect(runs).toBe(2);
    expect(get).toHaveBeenCalledTimes(1);
    expect(paths).toEqual(["/api/passkeys/step-up/options", "/api/passkeys/step-up/finish"]);
  });

  it.each([
    ["NotAllowedError", async () => Promise.reject(new DOMException("dismissed", "NotAllowedError"))],
    ["AbortError", async () => Promise.reject(new DOMException("The passkey prompt was aborted.", "AbortError"))],
    ["no credential", async () => null],
  ])("on a canceled prompt (%s) rejects StepUpCanceled and does not retry", async (_answer, prompt) => {
    stubPrompt(prompt);
    let runs = 0;
    const canceled = await withStepUp(async () => {
      runs += 1;
      throw new BrainError(403, "sign in again", "Failed to save connector");
    }).catch((err: unknown) => err);
    expect(canceled).toBeInstanceOf(StepUpCanceled);
    expect((canceled as Error).message).toBe("Nothing was changed.");
    expect(runs).toBe(1);
    expect(paths).toEqual(["/api/passkeys/step-up/options"]);
  });

  it("UPM-532 6.b two changes that go stale together share one passkey prompt, and both run again after it", async () => {
    const get = stubPrompt(async () => ({ toJSON: () => ({ id: "cred-1" }) }));
    const { runs, change } = staleChanges();

    expect(await Promise.all([change("first"), change("second")])).toEqual(["first", "second"]);
    expect(runs).toEqual({ first: 2, second: 2 });
    expect(get).toHaveBeenCalledTimes(1);
    expect(paths).toEqual(["/api/passkeys/step-up/options", "/api/passkeys/step-up/finish"]);
  });

  it("UPM-532 6.b two changes that go stale together share one passkey prompt, and a cancel reaches both", async () => {
    const get = stubPrompt(async () => null);
    const { runs, change } = staleChanges();

    const [first, second] = await Promise.all([
      change("first").catch((err: unknown) => err),
      change("second").catch((err: unknown) => err),
    ]);
    expect(first).toBeInstanceOf(StepUpCanceled);
    expect(second).toBeInstanceOf(StepUpCanceled);
    expect(runs).toEqual({ first: 1, second: 1 });
    expect(get).toHaveBeenCalledTimes(1);
    expect(paths).toEqual(["/api/passkeys/step-up/options"]);
  });

  it("UPM-532 6.b two changes that go stale together share one password dialog, and both run again after it", async () => {
    stubFetch(undefined, () => Response.json({ error: "use password" }, { status: 409 }));
    const get = stubPrompt(async () => ({ toJSON: () => ({}) }));
    const prompt = vi.fn<() => Promise<void>>(async () => undefined);
    setPasswordPrompt(prompt);
    const { runs, change } = staleChanges();

    expect(await Promise.all([change("first"), change("second")])).toEqual(["first", "second"]);
    expect(runs).toEqual({ first: 2, second: 2 });
    expect(prompt).toHaveBeenCalledTimes(1);
    expect(get).not.toHaveBeenCalled();
    expect(paths).toEqual(["/api/passkeys/step-up/options"]);
  });

  it("UPM-532 6.b two changes that go stale together share one password dialog, and a cancel reaches both", async () => {
    stubFetch(undefined, () => Response.json({ error: "use password" }, { status: 409 }));
    const get = stubPrompt(async () => ({ toJSON: () => ({}) }));
    setPasswordPrompt(async () => {
      throw new StepUpCanceled();
    });
    const { runs, change } = staleChanges();

    const [first, second] = await Promise.all([
      change("first").catch((err: unknown) => err),
      change("second").catch((err: unknown) => err),
    ]);
    expect(first).toBeInstanceOf(StepUpCanceled);
    expect(second).toBeInstanceOf(StepUpCanceled);
    expect(runs).toEqual({ first: 1, second: 1 });
    expect(get).not.toHaveBeenCalled();
    expect(paths).toEqual(["/api/passkeys/step-up/options"]);
  });

  it("UPM-532 with no dialog registered, a 409 use password is rejected and the change is not run again", async () => {
    stubFetch(undefined, () => Response.json({ error: "use password" }, { status: 409 }));
    const get = stubPrompt(async () => ({ toJSON: () => ({}) }));
    let runs = 0;
    await expect(
      withStepUp(async () => {
        runs += 1;
        throw new BrainError(403, "sign in again");
      }),
    ).rejects.toThrow("Try again.");
    expect(runs).toBe(1);
    expect(get).not.toHaveBeenCalled();
  });

  it("rejects a BrainError 401 when the step-up options find the session gone", async () => {
    stubFetch(undefined, () => Response.json({ error: "unauthorized" }, { status: 401 }));
    const get = stubPrompt(async () => ({ toJSON: () => ({}) }));
    let runs = 0;
    await expect(
      withStepUp(async () => {
        runs += 1;
        throw new BrainError(403, "sign in again");
      }),
    ).rejects.toMatchObject({ name: "BrainError", status: 401, error: "unauthorized" });
    expect(runs).toBe(1);
    expect(get).not.toHaveBeenCalled();
  });

  it("says the passkey was not accepted when step-up finish answers 401", async () => {
    stubFetch(() => Response.json({ error: "unauthorized" }, { status: 401 }));
    const get = stubPrompt(async () => ({ toJSON: () => ({ id: "cred-1" }) }));
    let runs = 0;
    await expect(
      withStepUp(async () => {
        runs += 1;
        throw new BrainError(403, "sign in again");
      }),
    ).rejects.toHaveProperty("message", "That passkey was not accepted. Use a passkey saved for this account.");
    expect(runs).toBe(1);
    expect(get).toHaveBeenCalledTimes(1);
    expect(paths).toEqual(["/api/passkeys/step-up/options", "/api/passkeys/step-up/finish"]);
  });

  it.each([
    ["a 403 that is not sign in again", new BrainError(403, "forbidden")],
    ["a 500", new BrainError(500, "sign in again")],
  ])("passes %s through without a prompt", async (_name, failure) => {
    const get = stubPrompt(async () => ({ toJSON: () => ({}) }));
    let runs = 0;
    await expect(
      withStepUp(async () => {
        runs += 1;
        throw failure;
      }),
    ).rejects.toBe(failure);
    expect(runs).toBe(1);
    expect(get).not.toHaveBeenCalled();
    expect(paths).toEqual([]);
  });
});
