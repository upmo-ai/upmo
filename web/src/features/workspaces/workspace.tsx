import { Text } from "@mantine/core";

/** The stub's workspace name. The brain's comes from GET /api/workspace. */
export const workspaceName = "Kodeeo Limited";

export function WorkspaceName({ name }: { name: string }) {
  return (
    <Text className="shell-workspace" fw={600} title={name}>
      {name}
    </Text>
  );
}
