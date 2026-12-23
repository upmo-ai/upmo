import type { Task } from "./types";

export function taskControls(task: Task, hasPendingApproval: boolean) {
  const manual = task.runner_owned !== true;
  const working = task.status === "Working";
  const open = task.status !== "Done" && task.status !== "Failed";
  const editable = task.can_edit === true;
  const owner = !manual && task.can_control === true && editable;
  const canSteer = owner && working && (task.phase === "Planning" || task.phase === "Working" || task.phase === "Verifying");

  // A runner task has no composer and says nothing about it.
  const note = !manual ? null
    : !open ? "This task is closed."
    : !editable ? "You have view-only access to this task."
    : null;

  return {
    composer: manual && open && editable,
    note,
    fund: owner && open,
    resume: canSteer && task.pause_reason != null && !hasPendingApproval
      && task.spentMicroUsd !== undefined && task.budgetMicroUsd !== undefined
      && task.spentMicroUsd < task.budgetMicroUsd,
    end: canSteer && task.pause_reason !== "ended",
    fail: editable && open,
  };
}
