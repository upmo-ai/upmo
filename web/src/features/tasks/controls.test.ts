import { describe, expect, it } from "vitest";

import { taskControls } from "./controls";
import type { Task } from "./types";

const runner: Task = {
  id: "task",
  title: "File the receipts",
  status: "Working",
  phase: "Planning",
  detail: "",
  result: "",
  runner_owned: true,
  can_control: true,
  can_edit: true,
  pause_reason: "limit",
  spentMicroUsd: 1_000_000,
  budgetMicroUsd: 2_000_000,
};

describe("taskControls", () => {
  it("lets the runner owner steer or fail and hides manual controls", () => {
    expect(taskControls(runner, false)).toEqual({
      composer: false, note: null, fund: true, resume: true, end: true, fail: true,
    });
  });

  it("lets an editor fail but keeps steering restricted to the owner", () => {
    expect(taskControls({ ...runner, can_control: false }, false)).toMatchObject({
      fund: false, resume: false, end: false, fail: true,
    });
    expect(taskControls({ ...runner, can_edit: false }, false)).toMatchObject({
      fund: false, resume: false, end: false, fail: false,
    });
    expect(taskControls({ ...runner, can_edit: undefined, can_control: undefined }, false)).toMatchObject({
      fund: false, resume: false, end: false, fail: false,
    });
  });

  it("keeps the composer and Fail on an open manual task, with no Pause", () => {
    expect(taskControls({ ...runner, runner_owned: false }, false)).toEqual({
      composer: true, note: null, fund: false, resume: false, end: false, fail: true,
    });
    expect(taskControls({ ...runner, runner_owned: false, status: "Needs approval" }, true)).toMatchObject({
      composer: true, fail: true,
    });
  });

  it("hides the composer on a closed or view-only manual task and says why", () => {
    const manual: Task = { ...runner, runner_owned: false };
    expect(taskControls({ ...manual, status: "Done" }, false)).toMatchObject({ composer: false, note: "This task is closed." });
    expect(taskControls({ ...manual, status: "Failed", can_edit: false }, false)).toMatchObject({
      composer: false, note: "This task is closed.",
    });
    expect(taskControls({ ...manual, can_edit: false }, false)).toMatchObject({
      composer: false, note: "You have view-only access to this task.",
    });
    expect(taskControls({ ...manual, can_edit: undefined }, false)).toMatchObject({
      composer: false, note: "You have view-only access to this task.",
    });
    expect(taskControls({ ...runner, status: "Done", can_edit: false }, false)).toMatchObject({ composer: false, note: null });
  });

  it.each(["Planning", "Working", "Verifying"] as const)("offers no Next phase control on a %s task", (phase) => {
    for (const runner_owned of [false, true]) {
      expect(taskControls({ ...runner, runner_owned, phase, pause_reason: null }, false)).not.toHaveProperty("advance");
    }
  });

  it.each(["Done", "Failed"] as const)("does not steer or fail a %s task", (status) => {
    expect(taskControls({ ...runner, status }, false)).toMatchObject({ fund: false, resume: false, end: false, fail: false });
  });

  it.each([
    { phase: "Preparing" },
    { status: "Needs approval" },
  ] satisfies Partial<Task>[])("allows funding but no end or resume with %j", (change) => {
    expect(taskControls({ ...runner, ...change }, false)).toMatchObject({ fund: true, resume: false, end: false, fail: true });
  });

  it.each([
    { pause_reason: "limit", resume: true, end: true },
    { pause_reason: "ended", resume: true, end: false },
    { pause_reason: "budget", resume: true, end: true },
  ] as const)("resumes a funded Verifying run paused by $pause_reason", ({ pause_reason, resume, end }) => {
    expect(taskControls({ ...runner, phase: "Verifying", pause_reason }, false)).toMatchObject({ resume, end });
  });

  it("keeps Resume closed on a Verifying run with a pending approval, no funds, or no control", () => {
    const verifying: Task = { ...runner, phase: "Verifying", pause_reason: "limit" };
    expect(taskControls(verifying, true).resume).toBe(false);
    expect(taskControls({ ...verifying, spentMicroUsd: 2_000_000 }, false).resume).toBe(false);
    expect(taskControls({ ...verifying, can_control: false }, false).resume).toBe(false);
  });

  it("ends an eligible run and resumes a paused run only with funds and no pending approval", () => {
    expect(taskControls({ ...runner, phase: "Working", pause_reason: null }, false)).toMatchObject({ end: true, resume: false });
    expect(taskControls({ ...runner, pause_reason: "budget" }, false).resume).toBe(true);
    expect(taskControls({ ...runner, pause_reason: "ended" }, false)).toMatchObject({ end: false, resume: true });
    expect(taskControls({ ...runner, pause_reason: "ended", spentMicroUsd: 2_000_000 }, false).resume).toBe(false);
    expect(taskControls({ ...runner, spentMicroUsd: 2_000_001 }, false).resume).toBe(false);
    expect(taskControls({ ...runner, spentMicroUsd: undefined }, false).resume).toBe(false);
    expect(taskControls({ ...runner, budgetMicroUsd: undefined }, false).resume).toBe(false);
    expect(taskControls(runner, true).resume).toBe(false);
  });
});
