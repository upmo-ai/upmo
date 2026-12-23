import { UnstyledButton } from "@mantine/core";
import { useDisclosure } from "@mantine/hooks";
import { Link, useNavigate } from "@tanstack/react-router";
import {
  IconBrain,
  IconBuilding,
  IconCalendar,
  IconChartBar,
  IconChecklist,
  IconHistory,
  IconHome,
  IconKey,
  IconLock,
  IconMessage,
  IconPlug,
  IconRobot,
  IconRoute,
  IconSearch,
  IconServer,
  IconSettings,
  IconShieldLock,
  IconUserCheck,
  IconUsers,
} from "@tabler/icons-react";
import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Dialog, Kbd, KbdGroup } from "@upmo-ai/components";

interface PaletteItem {
  to: string;
  label: string;
  group: "Pages" | "Workspace" | "Management";
  icon: typeof IconHome;
  meta: string;
}

const items: PaletteItem[] = [
  { to: "/", label: "Home", group: "Pages", icon: IconHome, meta: "Go to" },
  { to: "/chat", label: "Chat", group: "Pages", icon: IconMessage, meta: "Go to" },
  { to: "/tasks", label: "Tasks", group: "Pages", icon: IconChecklist, meta: "Go to" },
  { to: "/automations", label: "Automations", group: "Pages", icon: IconCalendar, meta: "Go to" },
  { to: "/agents", label: "Agents", group: "Pages", icon: IconRobot, meta: "Go to" },
  { to: "/knowledge", label: "Knowledge", group: "Workspace", icon: IconBrain, meta: "Go to" },
  { to: "/usage", label: "Usage", group: "Workspace", icon: IconChartBar, meta: "Go to" },
  { to: "/settings/providers", label: "Providers", group: "Workspace", icon: IconServer, meta: "Go to" },
  { to: "/settings/models", label: "Models and routes", group: "Workspace", icon: IconRoute, meta: "Go to" },
  { to: "/connectors", label: "Connectors", group: "Workspace", icon: IconPlug, meta: "Go to" },
  { to: "/personalization", label: "Personalization", group: "Workspace", icon: IconSettings, meta: "Go to" },
  { to: "/security", label: "Security", group: "Management", icon: IconShieldLock, meta: "Go to" },
  { to: "/tokens", label: "API tokens", group: "Management", icon: IconKey, meta: "Go to" },
  { to: "/admin/members", label: "Members", group: "Management", icon: IconUserCheck, meta: "Go to" },
  { to: "/admin/teams", label: "Teams", group: "Management", icon: IconUsers, meta: "Go to" },
  { to: "/admin/roles", label: "Roles", group: "Management", icon: IconLock, meta: "Go to" },
  { to: "/admin/workspace", label: "Workspace", group: "Management", icon: IconBuilding, meta: "Go to" },
  { to: "/admin/audit", label: "Audit log", group: "Management", icon: IconHistory, meta: "Go to" },
];

function highlightMatch(text: string, query: string): ReactNode {
  if (!query.trim()) return text;
  const index = text.toLowerCase().indexOf(query.toLowerCase().trim());
  if (index === -1) return text;
  const before = text.slice(0, index);
  const match = text.slice(index, index + query.trim().length);
  const after = text.slice(index + query.trim().length);
  return (
    <>
      {before}
      <mark>{match}</mark>
      {after}
    </>
  );
}

export function CommandLauncher({ adminPaths }: { adminPaths: string[] }) {
  const [opened, { open, close, toggle }] = useDisclosure(false);
  const [query, setQuery] = useState("");
  const [selectedIndex, setSelectedIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const navigate = useNavigate();
  const listId = useId();
  const optionId = (index: number) => `${listId}-${index}`;

  const filtered = useMemo(() => {
    // Each admin page shows only to a person whose role opens that page. Security and API tokens stay.
    const shown = items.filter((item) => !item.to.startsWith("/admin/") || adminPaths.includes(item.to));
    if (!query.trim()) return shown;
    const q = query.toLowerCase().trim();
    return shown.filter(
      (item) => item.label.toLowerCase().includes(q) || item.group.toLowerCase().includes(q),
    );
  }, [query, adminPaths]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        toggle();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [toggle]);

  const move = (step: number) => {
    if (filtered.length === 0) return;
    const next = (selectedIndex + step + filtered.length) % filtered.length;
    setSelectedIndex(next);
    document.getElementById(optionId(next))?.scrollIntoView({ block: "nearest" });
  };

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "ArrowDown") {
      e.preventDefault();
      move(1);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      move(-1);
    } else if (e.key === "Enter") {
      e.preventDefault();
      const target = filtered[selectedIndex];
      if (target) {
        close();
        void navigate({ to: target.to });
      }
    } else if (e.key === "Escape") {
      close();
    }
  };

  return (
    <>
      <UnstyledButton
        className="shell-launcher"
        aria-label="Search or jump to"
        onClick={() => {
          setQuery("");
          setSelectedIndex(0);
          open();
        }}
      >
        <IconSearch size={16} stroke={1.75} aria-hidden style={{ color: "var(--ink-muted)" }} />
        <span className="shell-launcher-text">Search or jump to…</span>
        <KbdGroup className="shell-launcher-keys">
          <Kbd>⌘</Kbd>
          <Kbd>K</Kbd>
        </KbdGroup>
      </UnstyledButton>
      <Dialog
        opened={opened}
        onClose={close}
        title="Go to"
        aria-label="Go to"
        size={560}
        radius="xl"
        className="u-cmd-modal"
        withCloseButton={false}
        padding={0}
      >
        <div className="u-cmd">
          <div className="u-cmd-input">
            <IconSearch size={18} stroke={1.75} aria-hidden style={{ color: "var(--ink-muted)" }} />
            <input
              ref={inputRef}
              placeholder="Search or jump to…"
              value={query}
              onChange={(e) => {
                setQuery(e.target.value);
                setSelectedIndex(0);
              }}
              onKeyDown={handleKeyDown}
              autoFocus
              role="combobox"
              aria-label="Search or jump to"
              aria-expanded="true"
              aria-controls={listId}
              aria-activedescendant={filtered.length > 0 ? optionId(selectedIndex) : undefined}
            />
            {/* Local key cap: the design-system Kbd is not clickable. */}
            <kbd className="u-kbd" onClick={close} style={{ cursor: "pointer" }}>
              Esc
            </kbd>
          </div>
          <div className="u-cmd-list" id={listId} role="listbox" aria-label="Pages">
            {filtered.length === 0 ? (
              <div className="u-cmd-item" style={{ color: "var(--ink-muted)", cursor: "default" }}>
                No match found for &ldquo;{query}&rdquo;.
              </div>
            ) : (
              filtered.map((item, index) => {
                const isSelected = index === selectedIndex;
                const Icon = item.icon;
                return (
                  <div key={`${item.to}:${item.label}`} id={optionId(index)} role="option" aria-selected={isSelected}>
                    <Link
                      to={item.to}
                      className="u-cmd-item"
                      data-active={isSelected ? "true" : undefined}
                      tabIndex={-1}
                      onClick={close}
                      onMouseMove={() => setSelectedIndex(index)}
                    >
                      <Icon size={18} stroke={1.75} className="u-icon" aria-hidden="true" />
                      <span>{highlightMatch(item.label, query)}</span>
                      <span className="u-cmd-meta" aria-hidden="true">
                        {item.meta}
                      </span>
                    </Link>
                  </div>
                );
              })
            )}
          </div>
          <div className="u-cmd-foot">
            <span>
              <KbdGroup>
                <Kbd>↑</Kbd>
                <Kbd>↓</Kbd>
              </KbdGroup>{" "}
              move
            </span>
            <span>
              <Kbd>Enter</Kbd> open
            </span>
            <span>
              <KbdGroup>
                <Kbd>⌘</Kbd>
                <Kbd>K</Kbd>
              </KbdGroup>{" "}
              toggle
            </span>
          </div>
        </div>
      </Dialog>
    </>
  );
}
