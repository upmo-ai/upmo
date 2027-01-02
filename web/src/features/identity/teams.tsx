import { Group, Stack, Text } from "@mantine/core";
import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { Button, Input, LoadError, PageHeader, Table } from "@upmo-ai/components";

import { useApi, useWrite } from "../../app/api";
import { readFailed } from "../../app/read-failed";
import {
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

  const memberList: { id: string; name: string; teams: string[] }[] = live
    ? (members.data ?? [])
    : (stubMembers.data ?? []).map((m) => ({ id: m.id, name: m.name, teams: m.teams }));

  const actor = members.data?.find((member) => member.id === session.data?.user_id);
  const held = choicesFor(actor?.role.id, roles.data ?? []);
  const canTeams = !live || held.includes("teams:manage");

  const teamList: LiveTeam[] = live ? (teams.data ?? []) : (stubTeams.data ?? []);
  const failed = [teams, members].filter(readFailed);

  // A mutation, so the shell says when it worked; the page shows its own error.
  const write = useWrite((job: { action: () => Promise<void>; done: string | null }) => job.action(), [], {
    shown: true,
    done: (_data, job) => job.done,
  });

  async function run(action: () => Promise<void>, done: string | null) {
    try {
      setError("");
      await write.mutateAsync({ action, done });
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  }

  return (
    <Stack gap="lg" className="settings-content">
      <PageHeader title="Teams" />
      {failed.length > 0 ? (
        <LoadError
          onRetry={() => {
            for (const read of failed) void read.refetch();
          }}
          retrying={failed.some((read) => read.isFetching)}
        >
          Failed to load teams.
        </LoadError>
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
              await memberWrite("/api/teams", "POST", { name: teamName.trim() });
              setTeamName("");
              await teams.refetch();
            }, "Team created.");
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
