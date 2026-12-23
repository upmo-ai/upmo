import { Text, Title } from "@mantine/core";
import { IconKey } from "@tabler/icons-react";
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useState } from "react";
import { Button, StatusAlert } from "@upmo-ai/components";

import { LoginAgreement } from "./agreement";
import { BrandLink } from "./brand";
import { createPasskeyFromLink, isCanceled, isUnsupported, unsupportedSentence } from "./passkeys";
import { takeSignInReturn } from "../features/knowledge/clip";

import "./sign-in.css";

export function LinkPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [message, setMessage] = useState("");
  const token = window.location.hash.replace(/^#/, "");

  const create = async () => {
    setMessage("");
    try {
      await createPasskeyFromLink(token);
      queryClient.clear();
      await navigate({ href: takeSignInReturn() });
    } catch (err) {
      setMessage(
        isCanceled(err)
          ? "The passkey prompt was canceled. Try again."
          : isUnsupported(err)
            ? unsupportedSentence
            : "This link cannot be used. Ask for a new one.",
      );
    }
  };

  return (
    <>
      <a className="shell-skip" href="#content">
        Skip to content
      </a>
      <main id="content" className="sign-in">
      <BrandLink className="sign-in-wordmark" />
      <Title order={1}>Create your passkey</Title>
      <div className="sign-in-actions">
        <Text>This link is the only step. It does not log you in until the passkey exists.</Text>
        <Button
          type="button"
          leftSection={<IconKey size={20} stroke={1.75} aria-hidden />}
          onClick={() => void create()}
        >
          Create your passkey
        </Button>
        {message ? (
          <StatusAlert tone="critical">
            {message}
          </StatusAlert>
        ) : null}
        <LoginAgreement />
      </div>
    </main>
    </>
  );
}
