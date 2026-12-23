package audit

func chatRoutes() []entry {
	return []entry{
		{pattern: "POST /api/chats", route: Route{Action: ChatCreate}},
		{pattern: "POST /api/chats/{id}", route: Route{Action: ChatMessage}},
		{pattern: "POST /api/chats/{id}/lines/{line}/retry", route: Route{Action: ChatRetry}},
		{pattern: "POST /api/chats/{id}/branch", route: Route{Action: ChatBranch}},
		{pattern: "POST /api/chats/{id}/stop", route: Route{Action: ChatStop}},
		{pattern: "POST /api/chats/{id}/holds/{hold}/approve", route: Route{Action: ChatHoldApprove}},
		{pattern: "POST /api/chats/{id}/holds/{hold}/deny", route: Route{Action: ChatHoldDeny}},
		{pattern: "DELETE /api/chats/{id}/allowances/{tool}", route: Route{Action: ChatAllowanceRevoke}},
		{pattern: "PUT /api/chats/{id}/share", route: Route{Action: ChatShare}},
		{pattern: "PATCH /api/chats/{id}", route: Route{Action: ChatUpdate}},
		{pattern: "DELETE /api/chats/{id}", route: Route{Action: ChatDelete}},
		{pattern: "PUT /api/chat/default", route: Route{Action: ChatDefaultSet}},
		{pattern: "DELETE /api/chat/default", route: Route{Action: ChatDefaultClear}},
		{pattern: "PUT /api/chat/default/summarize", route: Route{Action: ChatDefaultSet}},
		{pattern: "DELETE /api/chat/default/summarize", route: Route{Action: ChatDefaultClear}},
		{pattern: "POST /api/agents", route: Route{Action: AgentCreate}},
		{pattern: "PATCH /api/agents/{id}", route: Route{Action: AgentUpdate}},
		{pattern: "DELETE /api/agents/{id}", route: Route{Action: AgentDelete}},
	}
}
