import { SegmentedControl, UpmoProvider, type UpmoThemeName } from "@upmo-ai/components";
import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from "react";

export type ThemeChoice = UpmoThemeName | "system";

export const themeStorageKey = "upmo-theme";

const choices: { label: string; value: ThemeChoice }[] = [
  { label: "Light", value: "light" },
  { label: "Dark", value: "dark" },
  { label: "High contrast", value: "hc" },
  { label: "System", value: "system" },
];

function isChoice(value: string | null): value is ThemeChoice {
  return value === "light" || value === "dark" || value === "hc" || value === "system";
}

function readChoice(): ThemeChoice {
  try {
    const stored = localStorage.getItem(themeStorageKey);
    return isChoice(stored) ? stored : "system";
  } catch {
    return "system";
  }
}

function storeChoice(choice: ThemeChoice) {
  try {
    localStorage.setItem(themeStorageKey, choice);
  } catch {
    // Storage is blocked: the choice still applies for this page.
  }
}

const ThemeChoiceContext = createContext<{
  choice: ThemeChoice;
  setChoice: (choice: ThemeChoice) => void;
} | null>(null);

export function useThemeChoice() {
  const value = useContext(ThemeChoiceContext);
  if (!value) throw new Error("useThemeChoice needs AppProviders");
  return value;
}

export function ThemeSwitch() {
  const { choice, setChoice } = useThemeChoice();

  return (
    <SegmentedControl
      data-testid="theme-switch"
      size="xs"
      fullWidth
      value={choice}
      onChange={(value) => {
        if (isChoice(value)) setChoice(value);
      }}
      data={choices}
    />
  );
}

export function AppProviders({ children }: { children: ReactNode }) {
  const [choice, setChoiceState] = useState<ThemeChoice>(readChoice);
  const setChoice = useCallback((next: ThemeChoice) => {
    setChoiceState(next);
    storeChoice(next);
  }, []);
  const value = useMemo(() => ({ choice, setChoice }), [choice, setChoice]);

  return (
    <ThemeChoiceContext value={value}>
      <UpmoProvider theme={choice}>{children}</UpmoProvider>
    </ThemeChoiceContext>
  );
}
