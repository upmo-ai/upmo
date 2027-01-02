import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { expect } from "vitest";

type Answer = () => Response | Promise<Response>;

export const serverError = () => Response.json({ error: "internal" }, { status: 500 });

/** One read a test controls. It answers 500 until `next` is set; hold() keeps the next answer until it is released. */
export function failingRead() {
  const read = {
    count: 0,
    next: serverError as Answer,
    answer(): Response | Promise<Response> {
      read.count += 1;
      return read.next();
    },
    hold(): (response: Response) => void {
      let release!: (response: Response) => void;
      const answer = new Promise<Response>((resolve) => {
        release = resolve;
      });
      read.next = () => {
        read.next = serverError;
        return answer;
      };
      return release;
    },
  };
  return read;
}

type FailingRead = ReturnType<typeof failingRead>;

/** The load error with this message. The shell has its own read errors, so the button is looked up inside the alert. */
export function loadError(message: string) {
  const alert = screen.queryByText(message)?.closest<HTMLElement>('[role="alert"]');
  const button = alert && within(alert).queryByRole<HTMLButtonElement>("button", { name: "Try again" });
  return { text: alert?.textContent, button };
}

/** Waits out the three attempts, until the error can be retried. */
export async function findLoadError(message: string) {
  await waitFor(
    () => {
      expect(loadError(message).text).toBe(`${message}Try again`);
      expect(loadError(message).button?.disabled).toBe(false);
    },
    { timeout: 3000 },
  );
}

async function expectBusy(message: string) {
  // Lets the page render what the last answer or press changed.
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(loadError(message).text).toBe(`${message}Try again`);
  expect(loadError(message).button?.disabled).toBe(true);
}

/** Presses Try again with the answer held: the error stays, its button is busy and a second press sends nothing. */
export async function holdTryAgain(message: string, read: FailingRead, heldMessage = message) {
  const sent = read.count + 1;
  const release = read.hold();
  fireEvent.click(loadError(message).button!);
  await waitFor(() => expect(read.count).toBe(sent));
  await expectBusy(heldMessage);
  fireEvent.click(loadError(heldMessage).button!);
  await expectBusy(heldMessage);
  expect(read.count).toBe(sent);
  return release;
}

/** A held Try again that fails on all three attempts, then one that gets `good`. */
export async function failThenRecover(message: string, read: FailingRead, good: Answer, whileHeld: () => void) {
  await findLoadError(message);
  const release = await holdTryAgain(message, read);
  whileHeld();

  const sent = read.count;
  release(serverError());
  await waitFor(() => expect(read.count).toBe(sent + 1));
  await expectBusy(message);
  await findLoadError(message);
  expect(read.count).toBe(sent + 2);

  read.next = good;
  fireEvent.click(loadError(message).button!);
  await waitFor(() => expect(screen.queryByText(message)).toBeNull());
  expect(read.count).toBe(sent + 3);
}
