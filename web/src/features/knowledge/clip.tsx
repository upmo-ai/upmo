import { Group, Stack, Text, Title } from "@mantine/core";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { Button, PageHeader, Select, StatusAlert } from "@upmo-ai/components";

import {
  BrainError,
  KNOWLEDGE_FOLDERS_KEY,
  knowledgeFoldersQueryKey,
  knowledgeSourcesQueryKey,
  useApi,
  useWrite,
} from "../../app/api";
import { urlProblem, type ClipInput, type ClipSaved } from "./types";

import "./knowledge.css";

/** sessionStorage key. Its only allowed value is "/clip"; the URL never carries a return path. */
export const CLIP_RETURN_KEY = "upmo.clip.return";

/** sessionStorage key for any other page sign-in comes back to: a safe path and query, never a fragment. */
const RETURN_KEY = "upmo.return";

const signedOutPages = new Set(["/login", "/login/link", "/terms", "/privacy"]);

/** The path itself when it is a same-site page that needs a session, else null. */
function safeReturn(path: string): string | null {
  // eslint-disable-next-line no-control-regex -- control characters are what this refuses.
  if (path.length > 512 || !path.startsWith("/") || path.startsWith("//") || /[\\#\u0000-\u001f\u007f]/.test(path)) {
    return null;
  }
  const pathname = path.split("?")[0]!.replace(/\/+$/, "") || "/";
  return signedOutPages.has(pathname) ? null : path;
}

// True from the moment a logout is sent until it settles: a 401 on the way then is the logout, not an expiry.
let signingOut = false;

export function beginSignOut(): void {
  signingOut = true;
}

export function endSignOut(): void {
  signingOut = false;
}

export function isSigningOut(): boolean {
  return signingOut;
}

/** Forgets any page sign-in would come back to. */
export function clearSignInReturn(): void {
  try {
    sessionStorage.removeItem(CLIP_RETURN_KEY);
    sessionStorage.removeItem(RETURN_KEY);
  } catch {
    // Without storage nothing was kept.
  }
}

/** Remembers that sign-in should come back to /clip. */
export function rememberClipReturn(): void {
  if (signingOut) return;
  try {
    sessionStorage.setItem(CLIP_RETURN_KEY, "/clip");
  } catch {
    // Without storage the person lands on Home after sign-in.
  }
}

/** Remembers the page (pathname + search) sign-in should come back to; an unsafe path is not kept. */
export function rememberSignInReturn(path: string): void {
  if (signingOut) return;
  const safe = safeReturn(path);
  if (safe === null) return;
  if (safe === "/clip") {
    rememberClipReturn();
    return;
  }
  try {
    sessionStorage.setItem(RETURN_KEY, safe);
  } catch {
    // Without storage the person lands on Home after sign-in.
  }
}

/** Where sign-in goes next: /clip when its flag holds exactly that, else a safe remembered page, else Home. Clears both. */
export function takeSignInReturn(): string {
  try {
    const flag = sessionStorage.getItem(CLIP_RETURN_KEY);
    const stored = sessionStorage.getItem(RETURN_KEY);
    sessionStorage.removeItem(CLIP_RETURN_KEY);
    sessionStorage.removeItem(RETURN_KEY);
    if (flag === "/clip") return "/clip";
    return (stored === null ? null : safeReturn(stored)) ?? "/";
  } catch {
    return "/";
  }
}

/** localStorage key for the id of the last folder a clip was saved to. */
const FOLDER_KEY = "upmo.clip.folder";

function lastFolder(): string | null {
  try {
    return localStorage.getItem(FOLDER_KEY);
  } catch {
    return null;
  }
}

function rememberFolder(id: string): void {
  try {
    localStorage.setItem(FOLDER_KEY, id);
  } catch {
    // Storage is a convenience; the page works without it.
  }
}

const READY_MS = 1000;
const READY_LIMIT = 60;
/** The clip route's limit on the markdown, in UTF-8 bytes. */
const MAX_CLIP_BYTES = 128 * 1024;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

/** The clip in a Pounce message on this window from this origin, or null for any other message. */
function clipOf(event: MessageEvent): ClipInput | null {
  if (event.source !== window || event.origin !== window.location.origin) return null;
  const data: unknown = event.data;
  if (!isRecord(data) || data.source !== "pounce" || data.type !== "clip" || data.version !== 1) return null;
  const clip = data.clip;
  if (!isRecord(clip)) return null;
  const { url, title, markdown } = clip;
  if (typeof url !== "string" || typeof title !== "string" || typeof markdown !== "string") return null;
  return { url, title, markdown };
}

/** Why the clip cannot be saved, or null when it can. */
function clipProblem(clip: ClipInput): string | null {
  if (!clip.markdown.trim()) return "Paste some Markdown.";
  if (new TextEncoder().encode(clip.markdown).length > MAX_CLIP_BYTES) return "This clip is over 128 KiB.";
  return urlProblem(clip.url);
}

function post(message: Record<string, unknown>) {
  window.postMessage({ source: "upmo", version: 1, ...message }, window.location.origin);
}

export function ClipPage() {
  const api = useApi();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const folders = useQuery({
    queryKey: knowledgeFoldersQueryKey(),
    queryFn: () => api.knowledge.folders.list(),
  });
  const [clip, setClip] = useState<ClipInput | null>(null);
  const [choice, setChoice] = useState<string | null>(lastFolder);
  const [saved, setSaved] = useState<{ folderId: string; name: string } | null>(null);
  const [problem, setProblem] = useState("");
  // React state is not synchronous, so refs lock the first clip, the ready count and the one Save in flight.
  const accepted = useRef(false);
  const readySent = useRef(0);
  const saving = useRef(false);

  const editable = (folders.data ?? []).filter((folder) => folder.can_edit);
  const folder = editable.find((item) => item.id === choice) ?? editable[0];
  const loaded = folders.isSuccess;

  useEffect(() => {
    const onMessage = (event: MessageEvent) => {
      if (accepted.current) return;
      const next = clipOf(event);
      if (!next) return;
      accepted.current = true;
      setClip(next);
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, []);

  // Tell Pounce the page is ready until it sends a clip, at most 60 times.
  useEffect(() => {
    if (!loaded || clip) return;
    const ready = () => {
      if (accepted.current || readySent.current >= READY_LIMIT) return false;
      readySent.current += 1;
      post({ type: "clip-ready" });
      return true;
    };
    if (!ready()) return;
    const timer = setInterval(() => {
      if (!ready()) clearInterval(timer);
    }, READY_MS);
    return () => clearInterval(timer);
  }, [loaded, clip]);

  const save = useWrite(
    (input: { folderId: string; clip: ClipInput }) => api.knowledge.sources.addClip(input.folderId, input.clip),
    [KNOWLEDGE_FOLDERS_KEY],
    {
      shown: true,
      onSuccess: async (result: ClipSaved, input) => {
        await queryClient.invalidateQueries({ queryKey: knowledgeSourcesQueryKey(input.folderId) });
        rememberFolder(input.folderId);
        const name = editable.find((item) => item.id === input.folderId)?.name ?? "";
        setSaved({ folderId: input.folderId, name });
        post({ type: "clip-saved", id: result.id, revision: result.revision, skipped: result.skipped });
      },
      onError: async (cause) => {
        if (cause instanceof BrainError && cause.status === 401 && cause.error === "unauthorized") {
          rememberClipReturn();
          await navigate({ to: "/login" });
          return;
        }
        setProblem(cause.message);
      },
    },
  );

  const onSave = () => {
    if (saving.current || !clip || !folder) return;
    const refused = clipProblem(clip);
    setProblem(refused ?? "");
    if (refused) return;
    saving.current = true;
    save.mutate(
      { folderId: folder.id, clip },
      {
        onSettled: () => {
          saving.current = false;
        },
      },
    );
  };

  return (
    <Stack gap="lg">
      <PageHeader title="Clip" />
      {clip ? (
        <Stack gap="xs">
          {clip.title ? <Title order={2} size="h3">{clip.title}</Title> : null}
          <Text size="sm" c="dimmed">
            {clip.url}
          </Text>
          <pre className="clip-markdown">{clip.markdown}</pre>
        </Stack>
      ) : (
        <Text>Waiting for Pounce to send a clip.</Text>
      )}
      {folders.isError ? (
        <Group gap="xs">
          <Text role="alert" c="red">
            {folders.error.message || "Folders could not be loaded."}
          </Text>
          <Button type="button" variant="default" size="xs" onClick={() => void folders.refetch()}>
            Retry
          </Button>
        </Group>
      ) : null}
      {loaded && !saved ? (
        <Stack gap="sm" align="flex-start">
          {editable.length === 0 ? (
            <Text>You have no folder you can add to.</Text>
          ) : (
            <Select
              label="Folder"
              value={folder?.id ?? null}
              allowDeselect={false}
              disabled={save.isPending}
              data={editable.map((item) => ({ value: item.id, label: item.name }))}
              onChange={(next) => {
                if (next) setChoice(next);
              }}
            />
          )}
          <Button type="button" disabled={!clip || !folder} loading={save.isPending} onClick={onSave}>
            Save
          </Button>
          {problem ? <StatusAlert tone="critical">{problem}</StatusAlert> : null}
        </Stack>
      ) : null}
      {saved ? (
        <Stack gap="sm" align="flex-start">
          <Text>{`Saved to ${saved.name}.`}</Text>
          <Button
            type="button"
            variant="outline"
            onClick={() => void navigate({ to: "/knowledge/$folderId", params: { folderId: saved.folderId } })}
          >
            Open folder
          </Button>
        </Stack>
      ) : null}
    </Stack>
  );
}
