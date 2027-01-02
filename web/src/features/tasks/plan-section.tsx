import { Text, Title } from "@mantine/core";
import { useQueryClient } from "@tanstack/react-query";
import { Button, ConfirmDialog } from "@upmo-ai/components";
import { useId, useState } from "react";

import { APPROVALS_KEY, TASKS_KEY, useApi, useWrite } from "../../app/api";
import type { Task, TaskCheck, TaskFinding } from "./types";

const verdictWords = { pass: "Passed", fail: "Failed", unknown: "Undecided" } as const;

function findingState(finding: TaskFinding) {
  if (finding.state === "open") return finding.blocking ? "Open" : "Open, does not block";
  return finding.state === "fixed" ? "Fixed" : "Accepted";
}

/**
 * The task's plan, each criterion's last check of this plan and result, and
 * the findings of this plan. A model wrote all of it, so it is plain text.
 */
export function PlanSection({ task, canAccept }: { task: Task; canAccept: boolean }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const headingId = useId();
  const [seq, setSeq] = useState<number | null>(null);
  const accept = useWrite((n: number) => api.acceptFinding(task.id, n), [TASKS_KEY, APPROVALS_KEY], {
    shown: true,
    done: "Finding accepted.",
    onSuccess: () => setSeq(null),
  });
  if (!task.plan) return null;

  const current = new Map<string, TaskCheck>();
  for (const check of task.checks ?? []) {
    if (!check.stale) current.set(`${check.unit}:${check.criterion}`, check);
  }
  const keys = task.plan.units.flatMap((unit) => unit.criteria.map((crit) => `${unit.unit}:${crit.criterion}`));
  const passed = keys.filter((key) => current.get(key)?.verdict === "pass").length;
  const findings = (task.findings ?? []).filter(
    (finding) => finding.plan_digest === task.plan_digest && finding.state !== "dismissed",
  );
  const close = () => {
    // A refused accept may mean the task moved on, so it is read again.
    if (accept.isError) void queryClient.invalidateQueries({ queryKey: TASKS_KEY });
    accept.reset();
    setSeq(null);
  };

  return (
    <section className="task-plan" aria-labelledby={headingId}>
      <Title order={2} id={headingId}>Plan</Title>
      <Text size="sm">{`${passed} of ${keys.length} checks passed`}</Text>
      <ol className="task-plan-units">
        {task.plan.units.map((unit) => (
          <li key={unit.unit}>
            <span className="task-plan-unit-title" data-testid="plan-unit-title">{unit.title}</span>
            <ul className="subtask-tree task-plan-criteria">
              {unit.criteria.map((crit) => {
                const check = current.get(`${unit.unit}:${crit.criterion}`);
                const mine = findings.filter((item) => item.unit === unit.unit && item.criterion === crit.criterion);
                return (
                  <li key={crit.criterion} className="task-plan-criterion">
                    <span className="subtask-row">
                      <span>{crit.text}</span>
                      <Text span size="sm" fw={600}>{check ? verdictWords[check.verdict] : "Not checked yet"}</Text>
                    </span>
                    {crit.target ? <code>{crit.target}</code> : null}
                    {check && check.verdict !== "pass" && check.excerpt ? (
                      <Text size="sm" className="task-plan-excerpt">{check.excerpt}</Text>
                    ) : null}
                    {check?.same_model ? (
                      <Text size="sm" c="dimmed">Judged by the same model that did the work.</Text>
                    ) : null}
                    {mine.length > 0 ? (
                      <ul className="subtask-tree" aria-label="Findings">
                        {mine.map((finding) => (
                          <li key={finding.seq} className="task-plan-finding">
                            <span className="subtask-row">
                              <span>{finding.title}</span>
                              <Text span size="sm" fw={600} data-testid="finding-state">{findingState(finding)}</Text>
                            </span>
                            {finding.detail ? <Text size="sm">{finding.detail}</Text> : null}
                            {finding.evidence ? (
                              <Text size="sm" c="dimmed" className="task-plan-excerpt">{finding.evidence}</Text>
                            ) : null}
                            {canAccept && finding.state === "open" && finding.blocking ? (
                              <Button
                                size="xs"
                                variant="default"
                                onClick={() => {
                                  accept.reset();
                                  setSeq(finding.seq);
                                }}
                              >
                                Accept finding
                              </Button>
                            ) : null}
                          </li>
                        ))}
                      </ul>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          </li>
        ))}
      </ol>
      <ConfirmDialog
        opened={seq !== null}
        title="Accept this finding?"
        body="The checks stop counting it against this task. You cannot undo this."
        action="Accept finding"
        busy={accept.isPending}
        onClose={close}
        onConfirm={() => {
          if (seq !== null) accept.mutate(seq);
        }}
      >
        {accept.isError ? <Text role="alert" c="red" size="sm">{accept.error.message}</Text> : null}
      </ConfirmDialog>
    </section>
  );
}
