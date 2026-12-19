import { Stack, Title } from "@mantine/core";
import { useQuery } from "@tanstack/react-query";
import { StatusAlert } from "@upmo-ai/components";

import { Section } from "../ui/section";
import { providersQueryKey, tasksQueryKey, useApi } from "./api";

export { ChatPage } from "../features/chat/chat";

export function HomePage() {
  const api = useApi();
  const providers = useQuery({ queryKey: providersQueryKey(), queryFn: () => api.providers.list() });
  const tasks = useQuery({ queryKey: tasksQueryKey(), queryFn: () => api.listTasks() });

  // The chat page caches a provider list it could not load as null under the same key.
  if (providers.isError || tasks.isError || providers.data === null) {
    return (
      <Stack gap="md">
        <Title order={1}>Home</Title>
        <StatusAlert tone="critical" title="Home could not be loaded">
          Reload the page to try again.
        </StatusAlert>
      </Stack>
    );
  }
  if (!providers.data || !tasks.data) {
    return (
      <Stack gap="md">
        <Title order={1}>Home</Title>
      </Stack>
    );
  }
  if (providers.data.length === 0) {
    return (
      <Section
        title="Home"
        emptyTitle="Connect a provider"
        emptyBody="Upmo needs a model to do the work. Connect a provider first."
        emptyAction={{ label: "Add provider", to: "/settings/providers/new" }}
      />
    );
  }
  if (tasks.data.length === 0) {
    return (
      <Section
        title="Home"
        emptyTitle="Your first task"
        emptyBody="Give Upmo a goal. It plans the work, does it and checks the result while you do something else."
        emptyAction={{ label: "Create task", to: "/tasks" }}
      />
    );
  }
  return (
    <Section
      title="Home"
      emptyTitle="Open your tasks"
      emptyBody="Pick up where you left off."
      emptyAction={{ label: "Go to tasks", to: "/tasks" }}
    />
  );
}

export function AutomationsPage() {
  return (
    <Section
      title="Automations"
      emptyTitle="Run tasks on a schedule"
      emptyBody="A daily digest, a weekly review, a check every hour."
      emptyAction={{ label: "Add automation", to: "/automations" }}
    />
  );
}
