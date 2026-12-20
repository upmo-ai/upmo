import { Group, Stack, Text } from "@mantine/core";
import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { Button, Input, PageHeader, Table } from "@upmo-ai/components";

import { useApi } from "../../app/api";
import {
  ConfirmPassword,
  type LiveMember,
  type LiveRole,
  type LiveTeam,
  choicesFor,
  liveJSON,
  liveObject,
  memberWrite,
} from "./members";

import "./identity.css";

export function TeamsPage() {
  const api = useApi();
  const live = api.live;
  const teams = useQuery({
    queryKey: ["live-teams"],
    queryFn: () => liveJSON<LiveTeam[]>("/api/teams"),
    enabled: live,
  });
  const members = useQuery({
    queryKey: ["live-members"],
    queryFn: () => liveJSON<LiveMember[]>("/api/members"),
    enabled: live,
  });
  const roles = useQuery({
    queryKey: ["live-roles"],
    queryFn: () => liveJSON<LiveRole[]>("/api/roles"),
    enabled: live,
  });
  const session = useQuery({
    queryKey: ["live-member-session"],
    queryFn: () => liveObject<{ user_id: string; has_password: boolean }>("/api/session"),
    enabled: live,
  });
  const passkeys = useQuery({
    queryKey: ["live-member-passkeys"],
    queryFn: () => liveJSON<{ id: string }[]>("/api/passkeys"),
    enabled: live,
  });

  const stubMembers = useQuery({
    queryKey: ["stub-members-teams"],
    queryFn: () => api.members.list(),
    enabled: !live,
  });

  const stubTeams = useQuery({
    queryKey: ["stub-teams"],
    queryFn: () => api.shares.teams(),
    enabled: !live,
  });

  const [teamName, setTeamName] = useState("");
  const [error, setError] = useState("");

  const passkeyCount = passkeys.data?.length ?? 0;
  const memberList: { id: string; name: string; teams: string[] }[] = live
    ? (members.data ?? [])
    : (stubMembers.data ?? []).map((m) => ({ id: m.id, name: m.name, teams: m.teams }));

  const actor = members.data?.find((member) => member.id === session.data?.user_id);
  const held = choicesFor(actor?.role.id, roles.data ?? []);
  const canTeams = !live || held.includes("teams:manage");

  const teamList: LiveTeam[] = live ? (teams.data ?? []) : (stubTeams.data ?? []);
  const failed = [teams, members].filter((read) => read.isError);

  async function run(action: () => Promise<void>) {
    try {
      setError("");
      await action();
    } catch (err) {
      if (err instanceof ConfirmPassword) {
        setError(err.message);
        return;
      }
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  return (
    <Stack gap="lg" className="settings-content">
      <PageHeader title="Teams" />
      {failed.length > 0 ? (
        <Group gap="xs">
          <Text role="alert" c="red">
            Failed to load teams.
          </Text>
          <Button
            type="button"
            variant="default"
            size="xs"
            onClick={() => {
              for (const read of failed) void read.refetch();
            }}
          >
            Retry
          </Button>
        </Group>
      ) : null}
      {error ? (
        <Text role="alert" c="red">
          {error}
        </Text>
      ) : null}
      {canTeams ? (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            if (!teamName.trim()) return;
            void run(async () => {
              await memberWrite("/api/teams", "POST", { name: teamName.trim() }, passkeyCount);
              setTeamName("");
              await teams.refetch();
            });
          }}
        >
          <Group gap="sm" align="flex-end">
            <Input
              label="Team name"
              value={teamName}
              placeholder="e.g. Finance, Design"
              onChange={(event) => setTeamName(event.currentTarget.value)}
            />
            <Button type="submit" disabled={!teamName.trim()}>
              New team
            </Button>
          </Group>
        </form>
      ) : null}
      <Table.ScrollContainer minWidth={560}>
        <Table aria-label="Teams">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Team</Table.Th>
              <Table.Th>Members</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {teamList.map((team) => {
              const assigned = memberList.filter((m) => m.teams.includes(team.name));
              return (
                <Table.Tr key={team.id}>
                  <Table.Td fw={500}>{team.name}</Table.Td>
                  <Table.Td>
                    {assigned.length > 0 ? (
                      assigned.map((m) => m.name).join(", ")
                    ) : (
                      <Text span c="dimmed">
                        No members
                      </Text>
                    )}
                  </Table.Td>
                </Table.Tr>
              );
            })}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
    </Stack>
  );
}
