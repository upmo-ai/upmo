package audit

func taskRoutes() []entry {
	return []entry{
		{pattern: "POST /api/tasks", route: Route{Action: TaskCreate}},
		{pattern: "POST /api/tasks/{id}", route: Route{Action: TaskUpdate}},
		{pattern: "POST /api/tasks/{id}/end", route: Route{Action: TaskUpdate}},
		{pattern: "POST /api/tasks/{id}/resume", route: Route{Action: TaskUpdate}},
		{pattern: "POST /api/tasks/{id}/editor", route: Route{Action: TaskEditorOpen}},
		{pattern: "POST /api/tasks/{id}/findings/{seq}/accept", route: Route{Action: TaskFindingAccept}},
		{pattern: "PUT /api/tasks/{id}/share", route: Route{Action: TaskShare}},
		{pattern: "POST /api/approvals/{id}/approve", route: Route{Action: ApprovalApprove}},
		{pattern: "POST /api/approvals/{id}/deny", route: Route{Action: ApprovalDeny}},
		{pattern: "POST /api/automations", route: Route{Action: AutomationCreate}},
		{pattern: "PATCH /api/automations/{id}", route: Route{Action: AutomationUpdate}},
		{pattern: "DELETE /api/automations/{id}", route: Route{Action: AutomationDelete}},
	}
}
