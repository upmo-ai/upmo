/**
 * True only in a dev build started with VITE_UPMO_STUB=1. vite build turns
 * DEV into false, so a production bundle never picks the stub. env is read on
 * each call, so a test's vi.stubEnv reaches it.
 */
export function stubMode(env: { DEV?: boolean; VITE_UPMO_STUB?: string } = import.meta.env): boolean {
  return env.DEV === true && env.VITE_UPMO_STUB === "1";
}
