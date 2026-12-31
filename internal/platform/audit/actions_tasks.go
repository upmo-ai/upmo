package audit

// The task actions. A step of POST /api/tasks/{id} records one action per
// transition: the working cycle moves the task along (task.update), the chat
// line adds a line (task.chat), and the edges into Failed and Done change the
// task's status (task.status_change).
const (
	// TaskCreate opens one task.
	TaskCreate Action = "task.create"
	// TaskUpdate advances or plans a task: the working cycle.
	TaskUpdate Action = "task.update"
	// TaskChat appends one chat line to a task.
	TaskChat Action = "task.chat"
	// TaskStatusChange moves a task into Failed or Done.
	TaskStatusChange Action = "task.status_change"
	// TaskShare replaces one task's share.
	TaskShare Action = "task.share"
	// TaskEditorOpen starts a code editor session beside a task.
	TaskEditorOpen Action = "task.editor_open"
	// TaskRun admits one run of a task.
	TaskRun Action = "task.run"
	// ApprovalApprove settles a pending approval with an approve.
	ApprovalApprove Action = "approval.approve"
	// ApprovalDeny settles a pending approval with a deny.
	ApprovalDeny Action = "approval.deny"
	// TaskSettle records runner settlement charges.
	TaskSettle Action = "task.settle"
	// TaskFindingAccept accepts one review finding as the task owner.
	TaskFindingAccept Action = "task.finding_accept"
	// AutomationCreate stores a new automation, with a new template or the
	// caller's own one, or a duplicate.
	AutomationCreate Action = "automation.create"
	// AutomationUpdate edits an automation and its template.
	AutomationUpdate Action = "automation.update"
	// AutomationMode switches an automation on or off.
	AutomationMode Action = "automation.mode"
	// AutomationRun is a person's run now of an automation.
	AutomationRun Action = "automation.run"
	// AutomationDelete removes an automation and its fires.
	AutomationDelete Action = "automation.delete"
	// AutomationReassign gives an automation to another person.
	AutomationReassign Action = "automation.reassign"
)

func init() {
	register(TaskCreate, "task", classAPIActivity, activityUnknown, "runner_owned", "agent_id")
	register(TaskUpdate, "task", classAPIActivity, activityUnknown, "status", "budget", "paused", "pause_reason")
	register(TaskChat, "line", classAPIActivity, activityUnknown)
	register(TaskStatusChange, "task", classAPIActivity, activityUnknown, "status")
	register(TaskShare, "task", classAPIActivity, activityUnknown, "grants", "visibility")
	register(TaskEditorOpen, "task", classAPIActivity, activityUnknown)
	register(TaskRun, "run", classAPIActivity, activityUnknown, "state")
	register(ApprovalApprove, "approval", classAPIActivity, activityUnknown, "state")
	register(ApprovalDeny, "approval", classAPIActivity, activityUnknown, "state")
	register(TaskSettle, "task", classAPIActivity, activityUnknown, "amount", "spent", "paused", "claim_token", "mode")
	register(TaskFindingAccept, "task", classAPIActivity, activityUnknown, "seq", "state", "status")
	register(AutomationCreate, "automation", classAPIActivity, activityUnknown, "kind", "notify", "mode", "template_id")
	register(AutomationUpdate, "automation", classAPIActivity, activityUnknown, "kind", "notify", "budget")
	register(AutomationMode, "automation", classAPIActivity, activityUnknown, "mode")
	register(AutomationRun, "automation", classAPIActivity, activityUnknown, "task_id")
	register(AutomationDelete, "automation", classAPIActivity, activityUnknown)
	register(AutomationReassign, "automation", classAPIActivity, activityUnknown, "owner_user_id", "mode")
}
