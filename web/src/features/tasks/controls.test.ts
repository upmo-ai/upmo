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
      advance: false, pauseToggle: false, composer: false, fund: true, resume: true, end: true, fail: true,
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

  it("keeps the manual controls and Fail on an open manual task", () => {
    expect(taskControls({ ...runner, runner_owned: false }, false)).toEqual({
      advance: true, pauseToggle: true, composer: true, fund: false, resume: false, end: false, fail: true,
    });
    expect(taskControls({ ...runner, runner_owned: false, phase: "Verifying" }, false).advance).toBe(false);
    expect(taskControls({ ...runner, runner_owned: false }, true).advance).toBe(false);
    expect(taskControls({ ...runner, runner_owned: false, status: "Needs approval" }, true)).toMatchObject({
      advance: false, pauseToggle: false, composer: true, fail: true,
    });
  });

  it.each(["Done", "Failed"] as const)("does not steer or fail a %s task", (status) => {
    expect(taskControls({ ...runner, status }, false)).toMatchObject({ fund: false, resume: false, end: false, fail: false });
  });

  it.each([
    { phase: "Preparing" },
    { phase: "Verifying" },
    { status: "Needs approval" },
  ] satisfies Partial<Task>[])("allows funding but no end or resume with %j", (change) => {
    expect(taskControls({ ...runner, ...change }, false)).toMatchObject({ fund: true, resume: false, end: false, fail: true });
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
