package main

import "strings"

// rule names one critical path and its class. A path ending in "/" is a
// directory prefix; any other path is one file.
type rule struct {
	path, class string
}

const (
	classAccess   = "access"
	classSecurity = "security"
	classMoney    = "money"
)

// criticalRules are the access, security and money paths, in order. The
// first match wins. TestCriticalRulesExist keeps every path real.
var criticalRules = []rule{
	{"internal/identity/", classAccess},
	{"internal/gateway/domain/share.go", classAccess},
	{"internal/gateway/domain/route.go", classAccess},
	{"internal/gateway/adapters/postgres/routes.go", classAccess},
	{"internal/gateway/adapters/postgres/routes_crud.go", classAccess},
	{"internal/gateway/adapters/http/routes.go", classAccess},
	{"internal/gateway/app/routes.go", classAccess},
	{"internal/tasks/domain/share.go", classAccess},
	{"internal/tasks/app/share.go", classAccess},
	{"internal/tasks/adapters/postgres/share.go", classAccess},
	{"internal/tasks/adapters/http/share.go", classAccess},
	{"internal/chat/domain/share.go", classAccess},
	{"internal/chat/app/share.go", classAccess},
	{"internal/chat/app/policy.go", classAccess},
	{"internal/chat/adapters/postgres/share.go", classAccess},
	{"internal/chat/adapters/http/share.go", classAccess},
	{"internal/agents/domain/share.go", classAccess},
	{"web/src/features/identity/", classAccess},
	{"web/src/features/providers/sharing.ts", classAccess},
	{"web/src/features/models/rules.ts", classAccess},
	{"web/src/features/models/types.ts", classAccess},
	{"web/src/app/api.tsx", classAccess},
	{"web/src/app/brain-api.ts", classAccess},

	{"internal/platform/keys/", classSecurity},
	{"internal/platform/mcpauth/", classSecurity},
	{"internal/platform/svcsig/", classSecurity},
	{"internal/platform/webhooksig/", classSecurity},
	{"internal/platform/editorjwt/", classSecurity},
	{"internal/platform/runjwt/", classSecurity},
	{"internal/platform/trustfence/", classSecurity},
	{"internal/platform/writeguard/", classSecurity},
	{"internal/platform/tlscheck/", classSecurity},
	{"internal/platform/netguard/", classSecurity},
	{"internal/platform/secretchain/", classSecurity},
	{"internal/platform/audit/", classSecurity},
	{"internal/platform/backup/crypto.go", classSecurity},
	{"internal/platform/brainops/email_sealer.go", classSecurity},
	{"internal/platform/brainops/keys.go", classSecurity},
	{"internal/platform/brainops/passwords.go", classSecurity},
	{"internal/platform/brainops/reseal.go", classSecurity},
	{"internal/platform/config/devguard.go", classSecurity},
	{"internal/provision/", classSecurity},
	{"internal/runtime/domain/egress.go", classSecurity},
	{"internal/runtime/domain/sandbox.go", classSecurity},
	{"internal/runtime/domain/token.go", classSecurity},
	{"internal/runtime/app/task_sandboxes.go", classSecurity},
	{"internal/runtime/adapters/postgres/task_sandboxes.go", classSecurity},
	{"internal/runtime/adapters/sandboxd/", classSecurity},
	{"internal/sandboxd/", classSecurity},
	{"internal/gateway/keyring.go", classSecurity},
	{"internal/gateway/secrets.go", classSecurity},
	{"internal/gateway/domain/seal.go", classSecurity},
	{"internal/gateway/domain/guard.go", classSecurity},
	{"internal/gateway/adapters/keyservice/", classSecurity},
	{"internal/gateway/adapters/openrouter/keys.go", classSecurity},
	{"internal/gateway/app/openrouter.go", classSecurity},
	{"web/src/app/passkeys.ts", classSecurity},
	{"web/src/app/sign-in.tsx", classSecurity},
	{"web/src/app/stub-mode.ts", classSecurity},
	{"web/src/features/connectors/connector-form.tsx", classSecurity},
	{"web/src/features/providers/provider-form.tsx", classSecurity},
	{"web/src/features/providers/rules.ts", classSecurity},

	{"internal/gateway/domain/ledger.go", classMoney},
	{"internal/gateway/domain/limits.go", classMoney},
	{"internal/gateway/domain/override.go", classMoney},
	{"internal/gateway/domain/usage.go", classMoney},
	{"internal/gateway/app/dispatch.go", classMoney},
	{"internal/gateway/app/usage.go", classMoney},
	{"internal/gateway/app/usage_limits.go", classMoney},
	{"internal/gateway/adapters/http/usage.go", classMoney},
	{"internal/gateway/adapters/http/usage_limits.go", classMoney},
	{"internal/gateway/adapters/postgres/ledger.go", classMoney},
	{"internal/gateway/adapters/postgres/limits.go", classMoney},
	{"internal/gateway/adapters/postgres/overrides.go", classMoney},
	{"internal/gateway/adapters/postgres/usage.go", classMoney},
	{"internal/gateway/adapters/postgres/usage_daily.go", classMoney},
	{"internal/gateway/adapters/postgres/usage_limits.go", classMoney},
	{"internal/gateway/limits_check.go", classMoney},
	{"internal/gateway/usage_daily.go", classMoney},
	{"internal/kernel/escrow.go", classMoney},
	{"internal/tasks/domain/escrow.go", classMoney},
	{"internal/tasks/app/escrow.go", classMoney},
	{"internal/tasks/adapters/postgres/escrow.go", classMoney},
	{"web/src/features/providers/prices.tsx", classMoney},
	{"web/src/features/usage/", classMoney},
}

// classify returns the class of a repo-relative path, or "" when the path is
// not access, security or money code.
func classify(path string) string {
	for _, r := range criticalRules {
		if strings.HasSuffix(r.path, "/") && strings.HasPrefix(path, r.path) || path == r.path {
			return r.class
		}
	}
	return ""
}
