import { Stack, Text } from "@mantine/core";
import { useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { StatusAlert } from "@upmo-ai/components";

import { PROVIDERS_KEY, useApi, type OpenRouterFinish, type ProviderVisibility, type TestResult } from "../../app/api";
import { providerProblem } from "./rules";

const callbackPath = "/settings/providers/openrouter/callback";
const failed = "OpenRouter did not connect. Try again.";

/** Where the callback leaves the new account's key test for its edit page to show once. */
export function openRouterTestKey(providerId: string): string {
  return `upmo.openrouter.test.${providerId}`;
}

/** The key test the callback left for this account, or null. The edit page clears it once shown. */
export function savedOpenRouterTest(providerId: string | undefined): TestResult | null {
  if (!providerId) return null;
  try {
    const saved: unknown = JSON.parse(sessionStorage.getItem(openRouterTestKey(providerId)) ?? "");
    return saved && typeof saved === "object" && typeof (saved as TestResult).ok === "boolean" ? (saved as TestResult) : null;
  } catch {
    return null;
  }
}

function savedForm(state: string): Pick<OpenRouterFinish, "name" | "visibility" | "team_ids"> | null {
  try {
    const saved: unknown = JSON.parse(sessionStorage.getItem(`upmo.openrouter.${state}`) ?? "");
    if (!saved || typeof saved !== "object" || Array.isArray(saved)) return null;
    const form = saved as { name?: unknown; visibility?: unknown; team_ids?: unknown };
    const visibility: ProviderVisibility | null =
      form.visibility === "private" || form.visibility === "team" || form.visibility === "everyone" ? form.visibility : null;
    if (
      typeof form.name !== "string" ||
      form.name.trim() === "" ||
      visibility === null ||
      !Array.isArray(form.team_ids) ||
      form.team_ids.some((id) => typeof id !== "string") ||
      (visibility === "team" ? form.team_ids.length === 0 : form.team_ids.length !== 0)
    ) {
      return null;
    }
    return { name: form.name, visibility, team_ids: form.team_ids };
  } catch {
    return null;
  }
}

export function OpenRouterCallbackPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [error, setError] = useState(false);
  const finished = useRef(false);
  const [callback] = useState(() => {
    const query = new URLSearchParams(window.location.search);
    const state = query.get("state");
    const code = query.get("code");
    return { state, code, form: state && code ? savedForm(state) : null };
  });
  const invalid = !callback.state || !callback.code || !callback.form;

  useEffect(() => {
    if (finished.current) return;
    finished.current = true;
    const { state, code, form } = callback;
    window.history.replaceState(null, "", callbackPath);
    if (!state || !code || !form) {
      if (state) sessionStorage.removeItem(`upmo.openrouter.${state}`);
      return;
    }
    sessionStorage.removeItem(`upmo.openrouter.${state}`);

    void (async () => {
      try {
        const provider = await api.providers.openRouterFinish({ state, code, ...form });
        const tested = await api.providers
          .test({ provider: provider.provider, id: provider.id })
          .catch((err: unknown): TestResult => ({ ok: false, error: providerProblem(err) }));
        sessionStorage.setItem(openRouterTestKey(provider.id), JSON.stringify(tested));
        await queryClient.invalidateQueries({ queryKey: PROVIDERS_KEY });
        await navigate({ to: "/settings/providers/$providerId/edit", params: { providerId: provider.id } });
      } catch {
        setError(true);
      }
    })();
  }, [api.providers, callback, navigate, queryClient]);

  if (invalid || error) {
    return (
      <Stack gap="md" className="identity-page">
        <StatusAlert tone="critical">{failed}</StatusAlert>
        <Text>
          <Link to="/settings/providers/new">Start again</Link>
        </Text>
      </Stack>
    );
  }

  return <Text role="status">Connecting OpenRouter...</Text>;
}
