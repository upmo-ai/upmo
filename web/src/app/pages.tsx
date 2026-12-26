import { Badge } from "@upmo-ai/components";

import { Section } from "../ui/section";

export { ChatPage } from "../features/chat/chat";
export { HomePage } from "../features/home/home";

export function AutomationsPage() {
  return (
    <Section
      title="Automations"
      emptyTitle="Run tasks on a schedule"
      emptyBody="A daily digest, a weekly review, a check every hour."
    >
      <Badge color="gray" w="fit-content">
        Not available yet
      </Badge>
    </Section>
  );
}
