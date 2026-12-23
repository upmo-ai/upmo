import { Text } from "@mantine/core";
import { useNavigate, useRouterState } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { ConfirmDialog, Input } from "@upmo-ai/components";

import { BrainError } from "./api";
import { setPasswordPrompt, StepUpCanceled } from "./passkeys";
import { isSigningOut, rememberSignInReturn } from "../features/knowledge/clip";

// Ends the step-up: with no error once the password is confirmed, else with why it did not.
type Settle = (error?: unknown) => void;

/**
 * The one password dialog. withStepUp opens it when the server finds no passkey
 * to prompt for, and every change waiting on that step-up continues together.
 */
export function PasswordConfirm() {
  const navigate = useNavigate();
  const location = useRouterState({ select: (state) => state.location });
  const [password, setPassword] = useState("");
  const [problem, setProblem] = useState("");
  const [busy, setBusy] = useState(false);
  const [ask, setAsk] = useState<Settle | null>(null);
  const unanswered = useRef<Settle | null>(null);

  useEffect(() => {
    setPasswordPrompt(
      () =>
        new Promise<void>((resolve, reject) => {
          const settle: Settle = (error) => {
            unanswered.current = null;
            if (error === undefined) resolve();
            else reject(error);
          };
          unanswered.current = settle;
          setPassword("");
          setProblem("");
          setAsk(() => settle);
        }),
    );
    return () => {
      // Nobody can answer a dialog that is gone, so every change waiting on it is told nothing was changed.
      unanswered.current?.(new StepUpCanceled());
      setPasswordPrompt(null);
    };
  }, []);

  const close = () => {
    setPassword("");
    setProblem("");
    setAsk(null);
  };

  // Cancel, Escape and the scrim. A request in flight cannot be taken back, so it is left to finish.
  const cancel = () => {
    if (busy) return;
    ask?.(new StepUpCanceled());
    close();
  };

  const confirm = async () => {
    if (password === "" || busy) return;
    setBusy(true);
    try {
      const response = await fetch("/api/session/verify/password", {
        method: "POST",
        credentials: "include",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ password }),
      });
      if (response.ok) {
        ask?.();
        close();
        return;
      }
      const body = (await response.json().catch(() => null)) as { error?: string } | null;
      if (response.status === 401 && body?.error === "unauthorized") {
        ask?.(new BrainError(401, "unauthorized"));
        close();
        // The same as any signed-out answer: the way back to this page is kept.
        if (!isSigningOut()) {
          rememberSignInReturn(location.pathname + location.searchStr);
          void navigate({ to: "/login" });
        }
        return;
      }
      if (response.status === 403 && body?.error === "use passkey") {
        ask?.(new Error("This account has a passkey now. Try again to use it."));
        close();
        return;
      }
      if (response.status === 401) setPassword("");
      setProblem(
        response.status === 401
          ? "That password is wrong."
          : response.status === 429
            ? "Too many tries. Wait a minute, then try again."
            : "Try again.",
      );
    } catch {
      setProblem("Upmo can't reach the server. Try again.");
    } finally {
      setBusy(false);
    }
  };

  return (
    <ConfirmDialog
      opened={ask !== null}
      title="Confirm your password"
      body="Enter your password to continue."
      action="Confirm password"
      busy={busy}
      confirmDisabled={password === ""}
      onClose={cancel}
      onConfirm={() => void confirm()}
    >
      <Input
        label="Password"
        type="password"
        autoComplete="current-password"
        data-autofocus
        value={password}
        onChange={(event) => setPassword(event.currentTarget.value)}
        onKeyDown={(event) => {
          if (event.key === "Enter") {
            event.preventDefault();
            void confirm();
          }
        }}
      />
      {problem ? (
        <Text role="alert" c="red" size="sm">
          {problem}
        </Text>
      ) : null}
    </ConfirmDialog>
  );
}
