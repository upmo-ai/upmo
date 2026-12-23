import { Group, Stack, Text } from "@mantine/core";
import { useInfiniteQuery } from "@tanstack/react-query";
import { useState } from "react";
import { Button, Input, PageHeader, Select, Table } from "@upmo-ai/components";

import { useApi, type AuditEvent, type AuditFilter } from "../../app/api";

const outcomes = [
  { value: "", label: "All" },
  { value: "success", label: "success" },
  { value: "failure", label: "failure" },
  { value: "denied", label: "denied" },
];

const noFilter: AuditFilter = { action: "", outcome: "" };

/** Unix milliseconds as UTC "YYYY-MM-DD HH:MM:SS", the same on every machine. */
function auditTime(ms: number): string {
  return new Date(ms).toISOString().slice(0, 19).replace("T", " ");
}

/** Each event once, by metadata.uid, in the order the pages came. */
function unique(pages: AuditEvent[][]): AuditEvent[] {
  const seen = new Set<string>();
  return pages.flat().filter((event) => !seen.has(event.uid) && Boolean(seen.add(event.uid)));
}

export function AuditLogPage() {
  const api = useApi();
  const [draft, setDraft] = useState<AuditFilter>(noFilter);
  // Each Apply or Reset is a new generation: a new query key, so a reply still in flight for an older one never lands here.
  const [applied, setApplied] = useState({ filter: noFilter, generation: 0 });
  const events = useInfiniteQuery({
    queryKey: ["audit-events", applied.filter, applied.generation],
    queryFn: ({ pageParam }) => api.auditEvents(pageParam, applied.filter),
    initialPageParam: 0,
    getNextPageParam: (last) => (last.more ? last.next : undefined),
  });
  const rows = unique((events.data?.pages ?? []).map((page) => page.events));

  function apply(filter: AuditFilter) {
    setDraft(filter);
    setApplied((prev) => ({ filter, generation: prev.generation + 1 }));
  }

  return (
    <Stack gap="lg" className="settings-content">
      <PageHeader title="Audit log" />
      <form
        onSubmit={(event) => {
          event.preventDefault();
          apply({ action: draft.action.trim(), outcome: draft.outcome });
        }}
      >
        <Group align="end" gap="sm">
          <Input
            label="Action"
            value={draft.action}
            onChange={(event) => setDraft({ ...draft, action: event.currentTarget.value })}
          />
          <Select
            label="Outcome"
            value={draft.outcome}
            allowDeselect={false}
            data={outcomes}
            onChange={(next) => setDraft({ ...draft, outcome: next ?? "" })}
          />
          <Button type="submit">Apply</Button>
          <Button type="button" variant="default" onClick={() => apply(noFilter)}>
            Reset
          </Button>
        </Group>
      </form>
      {events.isError ? (
        <Group gap="xs">
          <Text role="alert" c="red">
            Could not load audit events.
          </Text>
          <Button type="button" variant="default" size="xs" onClick={() => void events.refetch()}>
            Retry
          </Button>
        </Group>
      ) : null}
      {events.isSuccess && rows.length === 0 ? <Text c="dimmed">No audit events found.</Text> : null}
      {rows.length > 0 ? (
        <Table.ScrollContainer minWidth={720}>
          <Table aria-label="Audit log">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Time</Table.Th>
                <Table.Th>Action</Table.Th>
                <Table.Th>Outcome</Table.Th>
                <Table.Th>Actor</Table.Th>
                <Table.Th>Resource</Table.Th>
                <Table.Th>Seq</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {rows.map((event) => (
                <Table.Tr key={event.uid}>
                  <Table.Td>{auditTime(event.time)}</Table.Td>
                  <Table.Td>{event.action || "-"}</Table.Td>
                  <Table.Td>{event.outcome || "-"}</Table.Td>
                  <Table.Td>{event.actor || "-"}</Table.Td>
                  <Table.Td>{event.resource || "-"}</Table.Td>
                  <Table.Td>{event.sequence}</Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      ) : null}
      {events.hasNextPage && !events.isError ? (
        <Group>
          <Button
            type="button"
            variant="default"
            disabled={events.isFetchingNextPage}
            onClick={() => void events.fetchNextPage()}
          >
            Load more
          </Button>
        </Group>
      ) : null}
    </Stack>
  );
}
