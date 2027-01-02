import { Group, Stack, Text } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Badge, Button, Checkbox, ConfirmDialog, Input, LoadError, PageHeader, Table } from "@upmo-ai/components";

import { useApi, useWrite } from "../../app/api";
import { readFailed } from "../../app/read-failed";
import { adminRolesQuery } from "../../app/shell";
import { RowAction } from "../../ui/icons";
import {
  type LiveMember,
  type LiveRole,
  canManageRoles,
  choicesFor,
  liveJSON,
  liveObject,
  memberWrite,
  roleActions,
  roleInstall,
  roleObjects,
} from "./members";

import "./identity.css";

const defaultStubRoles: LiveRole[] = [
  {
    id: "role-owner",
    name: "Owner",
    system: "owner",
    permissions: [
      ...roleObjects.flatMap((obj) => roleActions.map((act) => `${obj}:${act}`)),
      ...roleInstall,
      "owners:manage",
    ],
    members: 1,
  },
  {
    id: "role-admin",
    name: "Admin",
    system: "admin",
    permissions: [
      ...roleObjects.flatMap((obj) => roleActions.map((act) => `${obj}:${act}`)),
      ...roleInstall,
    ],
    members: 1,
  },
  {
    id: "role-member",
    name: "Member",
    system: "member",
    permissions: roleObjects.flatMap((obj) => ["create", "view", "edit", "share"].map((act) => `${obj}:${act}`)),
    members: 2,
  },
  {
    id: "role-viewer",
    name: "Viewer",
    system: "viewer",
    permissions: roleObjects.map((obj) => `${obj}:view`),
    members: 0,
  },
];

export function RolesCard({
  roles,
  held,
  canManage,
  onChanged,
  run,
}: {
  roles: LiveRole[];
  held: Set<string>;
  canManage: boolean;
  onChanged: () => Promise<void>;
  run: (action: () => Promise<void>, done: string | null) => Promise<void>;
}) {
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [selected, setSelected] = useState<string[]>([]);
  const [editing, setEditing] = useState<string | null>(null);
  const [deleting, setDeleting] = useState<LiveRole | null>(null);
  const [saving, setSaving] = useState(false);

  function start(role: LiveRole | null, copyName: string) {
    setEditing(role && role.system === "" ? role.id : null);
    setName(copyName);
    setSelected(role?.permissions ?? []);
    setOpen(true);
  }

  const catalog: string[] = [
    ...roleObjects.flatMap((object) => roleActions.map((action) => `${object}:${action}`)),
    ...roleInstall,
  ];
  // A permission the web does not know stays visible but is never sent: the brain refuses unknown names.
  const granted = selected.filter((permission) => catalog.includes(permission));
  const extra = selected.filter((permission) => !catalog.includes(permission));

  return (
    <Stack gap="sm">
      <PageHeader title="Roles" />
      {canManage ? (
        <div>
          <Button type="button" onClick={() => start(null, "")}>
            New role
          </Button>
        </div>
      ) : null}
      <Table.ScrollContainer minWidth={560}>
        <Table aria-label="Roles">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Name</Table.Th>
              <Table.Th ta="right">Permissions</Table.Th>
              <Table.Th ta="right">Members</Table.Th>
              {canManage ? <Table.Th aria-label="Role actions" ta="right">Actions</Table.Th> : null}
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {roles.map((role) => (
              <Table.Tr key={role.id}>
                <Table.Td>
                  <Group gap="xs" align="center" wrap="nowrap">
                    <Text fw={500}>{role.name}</Text>
                    {role.system ? (
                      <Badge variant="light" size="sm" radius="xl">
                        System
                      </Badge>
                    ) : null}
                  </Group>
                </Table.Td>
                <Table.Num>{(role.permissions ?? []).length}</Table.Num>
                <Table.Num>{role.members ?? 0}</Table.Num>
                {canManage ? (
                  <Table.Td>
                    <Group gap="xs" justify="flex-end" wrap="nowrap">
                      <Button
                        type="button"
                        variant="default"
                        size="xs"
                        onClick={() => {
                          void run(async () => {
                            await memberWrite(
                              `/api/roles/${role.id}/duplicate`,
                              "POST",
                              { name: `${role.name} copy` },
                            );
                            await onChanged();
                          }, "Role duplicated.");
                        }}
                      >
                        Duplicate {role.name}
                      </Button>
                      {role.system ? null : (
                        <RowAction
                          label="Edit"
                          concept="action.edit"
                          size={30}
                          onClick={() => start(role, role.name)}
                        />
                      )}
                      {role.system ? null : (
                        <RowAction
                          label="Delete"
                          concept="action.delete"
                          size={30}
                          onClick={() => setDeleting(role)}
                        />
                      )}
                    </Group>
                  </Table.Td>
                ) : null}
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
      <ConfirmDialog
        opened={open}
        title={editing ? "Edit role" : "New role"}
        body="Choose permissions this role may use."
        action="Save role"
        busy={saving}
        confirmDisabled={!name.trim() || granted.length === 0}
        onClose={() => setOpen(false)}
        onConfirm={() => {
          const id = editing;
          const payload = { name, permissions: granted };
          // Closed only once the write is done, so a refused or canceled save keeps what was typed.
          setSaving(true);
          void run(async () => {
            if (id) await memberWrite(`/api/roles/${id}`, "PUT", payload);
            else await memberWrite("/api/roles", "POST", payload);
            setOpen(false);
            await onChanged();
          }, "Role saved.").finally(() => setSaving(false));
        }}
      >
        <Input label="Role name" value={name} onChange={(event) => setName(event.currentTarget.value)} />
        <Stack gap="xs">
          {catalog.map((permission) => {
            const locked = !held.has(permission);
            return (
              <Checkbox
                key={permission}
                label={permission}
                checked={selected.includes(permission) || (locked && selected.includes(permission))}
                disabled={locked}
                onChange={(event) => {
                  setSelected((current) =>
                    event.currentTarget.checked
                      ? [...current, permission]
                      : current.filter((item) => item !== permission),
                  );
                }}
              />
            );
          })}
          {extra.map((permission) => (
            <Checkbox key={permission} label={permission} checked readOnly disabled />
          ))}
        </Stack>
      </ConfirmDialog>
      <ConfirmDialog
        opened={deleting !== null}
        title={deleting ? `Delete ${deleting.name}?` : "Delete this role?"}
        body={deleting ? `${deleting.name} will be deleted from this workspace.` : ""}
        action="Delete role"
        destructive
        onClose={() => setDeleting(null)}
        onConfirm={() => {
          const role = deleting;
          setDeleting(null);
          if (!role) return;
          void run(async () => {
            await memberWrite(`/api/roles/${role.id}`, "DELETE", null);
            await onChanged();
          }, "Role deleted.");
        }}
      />
    </Stack>
  );
}

export function RolesPage() {
  const live = useApi().live;
  const queryClient = useQueryClient();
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
  const members = useQuery({
    queryKey: ["live-members"],
    queryFn: () => liveJSON<LiveMember[]>("/api/members"),
    enabled: live,
  });

  const [error, setError] = useState("");
  // The stub has no roles: it shows the default ones to an owner.
  const roleList = live ? (roles.data ?? []) : defaultStubRoles;
  const actor = members.data?.find((member) => member.id === session.data?.user_id);
  const actorRoleId = live ? actor?.role.id : "role-owner";
  const held = choicesFor(actorRoleId, roleList);
  const canManage = canManageRoles(actorRoleId, roleList);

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
      {readFailed(roles) ? (
        <LoadError onRetry={() => void roles.refetch()} retrying={roles.isFetching}>
          Failed to load roles.
        </LoadError>
      ) : null}
      {error ? (
        <Text role="alert" c="red">
          {error}
        </Text>
      ) : null}
      <RolesCard
        roles={roleList}
        held={new Set(held.length > 0 ? held : roleList.flatMap((r) => r.permissions ?? []))}
        canManage={canManage}
        onChanged={async () => {
          // The shell and the /admin guard read the actor's permissions from the admin roles.
          await Promise.all([roles.refetch(), queryClient.invalidateQueries({ queryKey: adminRolesQuery().queryKey })]);
        }}
        run={run}
      />
    </Stack>
  );
}
