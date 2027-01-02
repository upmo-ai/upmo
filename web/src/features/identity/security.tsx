import { Group, Stack, Text, Title } from "@mantine/core";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useState } from "react";
import { Button, ConfirmDialog, Input, LoadError, PageHeader, StatusAlert } from "@upmo-ai/components";

import {
  BrainError,
  PASSKEYS_KEY,
  SESSION_KEY,
  meQueryKey,
  passkeysQueryKey,
  useApi,
  useWrite,
  type Passkey,
} from "../../app/api";
import {
  addPasskey,
  isCanceled,
  isUnsupported,
  removePasskey,
  renamePasskey,
  StepUpCanceled,
  StepUpRefused,
  unsupportedSentence,
  withStepUp,
} from "../../app/passkeys";
import { readFailed } from "../../app/read-failed";
import { beginSignOut, clearSignInReturn, endSignOut } from "../knowledge/clip";
import { formatDate } from "./format";
import { canRemovePasskey, canRemovePassword, lastPasskeyReason, lastPasswordReason } from "./rules";
import { RowAction } from "../../ui/icons";

import "./identity.css";

type PasswordMode = "set" | "change" | "remove";

const sessionNotEnded = "Could not log out that session. Try again.";
const sessionsNotEnded = "Could not log out everywhere. Try again.";

/** What a failed passkey change says: the step-up's own sentence, a canceled or unsupported prompt, else the fallback. */
export function passkeyProblem(err: unknown, fallback = "Try again."): string {
  return err instanceof StepUpCanceled || err instanceof StepUpRefused
    ? err.message
    : isCanceled(err)
      ? "The passkey prompt was canceled. Try again."
      : isUnsupported(err)
        ? unsupportedSentence
        : fallback;
}

/** The same failure with a worded message. A BrainError keeps its status and code, so a signed-out session still goes to sign in. */
export function reworded(cause: unknown, sentence: string): Error {
  return cause instanceof BrainError ? new BrainError(cause.status, cause.error, sentence) : new Error(sentence);
}

const passwordCopy: Record<PasswordMode, { title: string; body: string; action: string }> = {
  set: {
    title: "Set a password?",
    body: "This replaces logging in with a passkey only. You can still use a passkey.",
    action: "Set password",
  },
  change: {
    title: "Replace your current password?",
    body: "The current password is replaced and stops working.",
    action: "Change password",
  },
  remove: {
    title: "Remove your password?",
    body: "You will lose the ability to log in with a password.",
    action: "Remove password",
  },
};

export function SecurityPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  // The brain is read with fetch and never through api.passkeys or api.password, which only the stub has.
  const live = api.live;
  const me = useQuery({ queryKey: meQueryKey(), queryFn: () => api.me.current() });
  const passkeys = useQuery({ queryKey: passkeysQueryKey(), queryFn: () => api.passkeys.list(), enabled: !live });
  const livePasskeys = useQuery({
    queryKey: ["live-passkeys"],
    queryFn: () => liveJSON<LivePasskey[]>("/api/passkeys", "Failed to load passkeys."),
    enabled: live,
  });
  const liveSessions = useQuery({
    queryKey: ["live-sessions"],
    queryFn: () => liveJSON<LiveSession[]>("/api/sessions", "Failed to load sessions."),
    enabled: live,
  });
  const [adding, setAdding] = useState(false);
  const [addName, setAddName] = useState("Passkey");
  const [renameId, setRenameId] = useState<string | null>(null);
  const [renameName, setRenameName] = useState("");
  const [removeId, setRemoveId] = useState<string | null>(null);
  const liveAccount = useQuery({
    queryKey: ["live-session"],
    queryFn: () => liveObject<{ has_password?: boolean }>("/api/session"),
    enabled: live,
  });
  const [passwordMode, setPasswordMode] = useState<PasswordMode | null>(null);
  const [passwordDraft, setPasswordDraft] = useState("");
  const [notice, setNotice] = useState("");
  const passkeyRead = live ? livePasskeys : passkeys;
  const navigate = useNavigate();
  const [sessionProblem, setSessionProblem] = useState("");
  const [endingAll, setEndingAll] = useState(false);

  // This device's session is over: drop every cached read and sign in again.
  const leave = async () => {
    try {
      await queryClient.cancelQueries();
      await navigate({ to: "/login" });
      queryClient.clear();
      clearSignInReturn();
    } finally {
      endSignOut();
    }
  };
  const endSession = useMutation({
    // This device's own session leaves for /login and says nothing.
    meta: { shown: true, done: (result: unknown) => (result === "ended" ? "Session ended." : null) },
    mutationFn: async (item: LiveSession) => {
      const response = await fetch(`/api/sessions/${item.id}`, { method: "DELETE", credentials: "include" });
      if (response.status === 401 || (response.ok && item.current)) return "signed out";
      if (!response.ok) throw new Error(sessionNotEnded);
      return "ended";
    },
    onMutate: (item) => {
      setSessionProblem("");
      if (item.current) beginSignOut();
    },
    onSuccess: async (result) => {
      if (result === "signed out") {
        await leave();
        return;
      }
      endSignOut();
      await queryClient.invalidateQueries({ queryKey: ["live-sessions"] });
    },
    onError: () => {
      endSignOut();
      setSessionProblem(sessionNotEnded);
    },
  });
  const endAll = useMutation({
    meta: { shown: true },
    mutationFn: async () => {
      const response = await fetch("/api/sessions", { method: "DELETE", credentials: "include" });
      if (!response.ok && response.status !== 401) throw new Error(sessionsNotEnded);
    },
    onMutate: () => {
      setSessionProblem("");
      beginSignOut();
    },
    onSuccess: leave,
    onError: () => {
      endSignOut();
      setEndingAll(false);
      setSessionProblem(sessionsNotEnded);
    },
  });

  const refresh = async () => {
    await queryClient.invalidateQueries({ queryKey: passkeysQueryKey() });
    await queryClient.invalidateQueries({ queryKey: meQueryKey() });
  };

  const add = useWrite(
    async () => {
      if (live) {
        await addPasskey();
        return;
      }
      await api.passkeys.add(addName);
    },
    [PASSKEYS_KEY, SESSION_KEY],
    {
      shown: true,
      done: "Passkey added.",
      onSuccess: async () => {
        setAdding(false);
        setAddName("Passkey");
        setNotice("");
        await queryClient.invalidateQueries({ queryKey: ["live-passkeys"] });
        await queryClient.invalidateQueries({ queryKey: ["live-sessions"] });
      },
      onError: (err) => {
        setNotice(passkeyProblem(err));
      },
    },
  );
  const rename = useWrite(
    async () => {
      if (!renameId) throw new Error("Passkey missing.");
      try {
        if (live) await renamePasskey(renameId, renameName);
        else await api.passkeys.rename(renameId, renameName);
      } catch (cause) {
        throw reworded(cause, passkeyProblem(cause, "Could not rename the passkey. Try again."));
      }
    },
    [PASSKEYS_KEY],
    {
      done: "Passkey renamed.",
      onSuccess: async () => {
        setRenameId(null);
        await queryClient.invalidateQueries({ queryKey: ["live-passkeys"] });
      },
    },
  );
  const remove = useWrite(
    async () => {
      if (!removeId) throw new Error("Passkey missing.");
      try {
        if (live) await removePasskey(removeId);
        else await api.passkeys.remove(removeId);
      } catch (cause) {
        throw reworded(cause, passkeyProblem(cause, "Could not remove the passkey. Try again."));
      }
    },
    [PASSKEYS_KEY, SESSION_KEY],
    {
      done: "Passkey removed.",
      onSuccess: async () => {
        setRemoveId(null);
        await queryClient.invalidateQueries({ queryKey: ["live-passkeys"] });
        await queryClient.invalidateQueries({ queryKey: ["live-sessions"] });
      },
    },
  );
  const list = live
    ? (livePasskeys.data ?? []).map((item) => ({
        id: item.id,
        name: item.name,
        added: item.added,
        lastUsed: item.last_used ?? item.added,
      }))
    : (passkeys.data ?? []);
  // The mode is the variable, so the message reads the mode the save ran with.
  const savePassword = useMutation({
    meta: { shown: true, done: (_data: unknown, mode: unknown) => (mode === "remove" ? "Password removed." : "Password saved.") },
    mutationFn: async (mode: PasswordMode | null) => {
      if (live) return saveLivePassword(mode, passwordDraft);
      if (mode === "set") return api.password.set();
      if (mode === "change") return api.password.change();
      return api.password.remove();
    },
    onSuccess: async () => {
      setPasswordMode(null);
      setPasswordDraft("");
      setNotice("");
      await refresh();
      await queryClient.invalidateQueries({ queryKey: ["live-session"] });
    },
    onError: (err) => {
      setNotice(err instanceof Error ? err.message : "Try again.");
    },
  });

  const passwordSet = liveAccount.data
    ? Boolean(liveAccount.data.has_password)
    : (me.data?.passwordSet ?? false);
  const allowPasskeyRemoval = canRemovePasskey(list.length, passwordSet);
  const allowPasswordRemoval = canRemovePassword(list.length, passwordSet);
  const removing = list.find((item) => item.id === removeId) ?? null;
  const passwordDialog = passwordMode ? passwordCopy[passwordMode] : null;
  const passwordNeedsValue = passwordMode === "set" || passwordMode === "change";

  return (
    <Stack gap="lg">
      <PageHeader title="Security" />
      {live && readFailed(livePasskeys) ? (
        <LoadError onRetry={() => void livePasskeys.refetch()} retrying={livePasskeys.isFetching}>
          {livePasskeys.error?.message ?? "Failed to load passkeys."}
        </LoadError>
      ) : null}
      {passkeys.isError ? (
        <Text role="alert" c="red">
          {passkeys.error?.message ?? "Failed to load passkeys."}
        </Text>
      ) : null}
      {me.data && passkeyRead.data ? (
        <>
          <Stack gap="sm">
            <Title order={2}>Passkeys</Title>
            <ul className="record-list" aria-label="Passkeys">
              {list.map((passkey) => (
                <PasskeyRow
                  key={passkey.id}
                  passkey={passkey}
                  renaming={renameId === passkey.id}
                  renameName={renameName}
                  onRenameName={setRenameName}
                  onStartRename={() => {
                    setRenameId(passkey.id);
                    setRenameName(passkey.name);
                  }}
                  onCancelRename={() => setRenameId(null)}
                  onSaveRename={() => rename.mutate()}
                  canRemove={allowPasskeyRemoval}
                  onRemove={() => setRemoveId(passkey.id)}
                />
              ))}
            </ul>
            {adding ? (
              <Stack gap="xs">
                <Text>Confirm this passkey to finish adding it.</Text>
                <Input
                  label="Passkey name"
                  value={addName}
                  onChange={(event) => setAddName(event.currentTarget.value)}
                />
                <Group gap="xs">
                  <Button
                    type="button"
                    disabled={add.isPending || addName.trim().length === 0}
                    onClick={() => add.mutate()}
                  >
                    Confirm passkey
                  </Button>
                  <Button type="button" variant="default" onClick={() => setAdding(false)}>
                    Cancel
                  </Button>
                </Group>
              </Stack>
            ) : (
              <div>
                <Button type="button" disabled={live && add.isPending} onClick={() => (live ? add.mutate() : setAdding(true))}>
                  Add passkey
                </Button>
                {notice ? <Text role="status">{notice}</Text> : null}
              </div>
            )}
          </Stack>
          {liveSessions.data ? (
            <Stack gap="sm">
              <Title order={2}>Where you're logged in</Title>
              <ul className="record-list" aria-label="Sessions">
                {liveSessions.data.map((item) => (
                  <li className="record" key={item.id}>
                    <Text fw={600}>{item.current ? "This session" : item.user_agent || "Session"}</Text>
                    <Text size="sm">Logged in {formatDate(item.signed_in_at)}</Text>
                    <Button
                      type="button"
                      variant="default"
                      disabled={endSession.isPending || endAll.isPending}
                      onClick={() => endSession.mutate(item)}
                    >
                      Log out
                    </Button>
                  </li>
                ))}
              </ul>
              {sessionProblem ? <StatusAlert tone="critical">{sessionProblem}</StatusAlert> : null}
              <div>
                <Button
                  type="button"
                  variant="default"
                  disabled={endSession.isPending || endAll.isPending}
                  onClick={() => setEndingAll(true)}
                >
                  Log out everywhere
                </Button>
              </div>
            </Stack>
          ) : null}
          <Stack gap="sm">
            <Title order={2}>Password</Title>
            <Text>{passwordSet ? "A password is set." : "No password is set."}</Text>
            {passwordSet ? (
              <Group gap="xs">
                <Button type="button" variant="default" onClick={() => setPasswordMode("change")}>
                  Change password
                </Button>
                <Button
                  type="button"
                  variant="default"
                  disabled={!allowPasswordRemoval}
                  onClick={() => setPasswordMode("remove")}
                >
                  Remove password
                </Button>
              </Group>
            ) : (
              <div>
                <Button type="button" onClick={() => setPasswordMode("set")}>
                  Set password
                </Button>
              </div>
            )}
            {passwordSet && !allowPasswordRemoval ? <Text size="sm">{lastPasswordReason}</Text> : null}
          </Stack>
        </>
      ) : null}
      <ConfirmDialog
        opened={removing !== null}
        title={removing ? `Remove the ${removing.name} passkey?` : "Remove this passkey?"}
        body="You will lose this way to log in."
        action="Remove passkey"
        destructive
        busy={remove.isPending}
        onClose={() => setRemoveId(null)}
        onConfirm={() => remove.mutate()}
      />
      <ConfirmDialog
        opened={endingAll}
        title="Log out everywhere?"
        body="This ends every session, this one included. You will need to log in again."
        action="Log out everywhere"
        destructive
        busy={endAll.isPending}
        onClose={() => setEndingAll(false)}
        onConfirm={() => endAll.mutate()}
      />
      <ConfirmDialog
        opened={passwordDialog !== null}
        title={passwordDialog?.title ?? "Password"}
        body={passwordDialog?.body ?? ""}
        action={passwordDialog?.action ?? "Continue"}
        busy={savePassword.isPending}
        confirmDisabled={passwordNeedsValue && [...passwordDraft].length < 15}
        onClose={() => {
          setPasswordMode(null);
          setPasswordDraft("");
        }}
        onConfirm={() => savePassword.mutate(passwordMode)}
      >
        {passwordNeedsValue ? (
          <Input
            label="New password"
            type="password"
            value={passwordDraft}
            onChange={(event) => setPasswordDraft(event.currentTarget.value)}
          />
        ) : null}
      </ConfirmDialog>
    </Stack>
  );
}

type LivePasskey = { id: string; name: string; added: string; last_used: string | null };
type LiveSession = { id: string; user_agent: string; signed_in_at: string; current: boolean };

async function liveObject<T extends object>(path: string): Promise<T | null> {
  try {
    const response = await fetch(path, { credentials: "include" });
    if (!response.ok) return null;
    const body: unknown = await response.json();
    if (!body || typeof body !== "object" || Array.isArray(body)) return null;
    return body as T;
  } catch {
    return null;
  }
}

async function saveLivePassword(mode: PasswordMode | null, password: string): Promise<void> {
  // A refusal must throw here: withStepUp counts any returned Response as done.
  const send = async () => {
    const response =
      mode === "remove"
        ? await fetch("/api/password", { method: "DELETE", credentials: "include" })
        : await fetch("/api/password", {
            method: "PUT",
            credentials: "include",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ password }),
          });
    if (response.ok) return;
    let message = "";
    try {
      const body = (await response.json()) as { error?: string };
      message = body.error ?? "";
    } catch {
      // The status is enough when the body is not JSON.
    }
    if (response.status === 403 && message === "sign in again") throw new BrainError(403, "sign in again");
    throw new Error(message || "Try again.");
  };
  await withStepUp(send);
}

export async function liveJSON<T>(path: string, failure: string): Promise<T> {
  const response = await fetch(path, { credentials: "include" });
  // Read the body even on a refusal: an unread body keeps the request open.
  const body: unknown = await response.json().catch(() => null);
  if (!response.ok || !Array.isArray(body)) throw new Error(failure);
  return body as T;
}

function PasskeyRow({
  passkey,
  renaming,
  renameName,
  onRenameName,
  onStartRename,
  onCancelRename,
  onSaveRename,
  canRemove,
  onRemove,
}: {
  passkey: Passkey;
  renaming: boolean;
  renameName: string;
  onRenameName: (value: string) => void;
  onStartRename: () => void;
  onCancelRename: () => void;
  onSaveRename: () => void;
  canRemove: boolean;
  onRemove: () => void;
}) {
  return (
    <li className="record">
      {renaming ? (
        <Group gap="xs" wrap="wrap">
          <Input
            aria-label={`New name for ${passkey.name}`}
            value={renameName}
            onChange={(event) => onRenameName(event.currentTarget.value)}
          />
          <Button type="button" disabled={renameName.trim().length === 0} onClick={onSaveRename}>
            Save name
          </Button>
          <Button type="button" variant="default" onClick={onCancelRename}>
            Cancel
          </Button>
        </Group>
      ) : (
        <>
          <div className="record-main">
            <Text fw={600} size="sm">{passkey.name}</Text>
            <Group gap="xs">
              <Text size="xs" c="dimmed">Added {formatDate(passkey.added)}</Text>
              <Text size="xs" c="dimmed">·</Text>
              <Text size="xs" c="dimmed">Last used {formatDate(passkey.lastUsed)}</Text>
            </Group>
            {!canRemove && <Text size="xs" c="dimmed">{lastPasskeyReason}</Text>}
          </div>
          <div className="record-actions">
            <RowAction label="Edit" concept="action.edit" onClick={onStartRename} />
            <RowAction
              label="Remove"
              concept="action.delete"
              disabled={!canRemove}
              onClick={onRemove}
            />
          </div>
        </>
      )}
    </li>
  );
}
