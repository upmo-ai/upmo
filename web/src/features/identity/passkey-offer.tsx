import { Group } from "@mantine/core";
import { useQuery } from "@tanstack/react-query";
import { Icon, IconButton, StatusAlert } from "@upmo-ai/components";

import { meQueryKey, passkeysQueryKey, useApi, useWrite } from "../../app/api";
import { addPasskey } from "../../app/passkeys";
import { showPasskeyOffer } from "./rules";
import { liveJSON, passkeyProblem, reworded } from "./security";

import "./identity.css";

const LIVE_PASSKEYS_KEY = ["live-passkeys"] as const;

export function PasskeyOffer() {
  const api = useApi();
  const me = useQuery({
    queryKey: meQueryKey(),
    queryFn: () => api.me.current(),
  });
  // The session sends no passkey count, so the brain's own list says whether there is one.
  const livePasskeys = useQuery({
    queryKey: LIVE_PASSKEYS_KEY,
    queryFn: () => liveJSON<unknown[]>("/api/passkeys", "Failed to load passkeys."),
    enabled: api.live,
  });

  const hide = async () => {
    try {
      await api.me.dismissPasskeyOffer();
    } catch (cause) {
      throw reworded(cause, "Could not hide the offer. Try again.");
    }
  };

  // The brain makes a real passkey; the stub keeps a sample one. A failed or
  // canceled add keeps the offer up, and the shell says why.
  const accept = useWrite(
    async () => {
      try {
        await (api.live ? addPasskey() : api.passkeys.add("This device"));
      } catch (cause) {
        throw reworded(cause, passkeyProblem(cause, "Could not add the passkey. Try again."));
      }
      await hide();
    },
    [meQueryKey(), passkeysQueryKey(), LIVE_PASSKEYS_KEY],
    { done: "Passkey added." },
  );
  const dismiss = useWrite(hide, [meQueryKey()]);

  const data = me.data;
  // Live: hidden while the list is read; a failed list leaves the count unknown, which keeps the offer.
  if (!data || (api.live && livePasskeys.isPending)) return null;
  const passkeyCount = api.live ? (livePasskeys.isSuccess ? livePasskeys.data.length : undefined) : data.passkeyCount;
  if (
    !showPasskeyOffer({
      method: data.signIn,
      dismissed: data.offerDismissed,
      passkeyCount,
    })
  ) {
    return null;
  }

  return (
    <div className="passkey-offer" role="region" aria-label="Add a passkey for next time">
      <StatusAlert tone="info" onDismiss={() => dismiss.mutate()} dismissLabel="Not now">
        <Group justify="space-between" align="center" gap="sm" wrap="nowrap">
          <span>Add a passkey for next time</span>
          <IconButton aria-label="Add passkey" variant="subtle" size={28} onClick={() => accept.mutate()}>
            <Icon concept="object.key" size={16} />
          </IconButton>
        </Group>
      </StatusAlert>
    </div>
  );
}
