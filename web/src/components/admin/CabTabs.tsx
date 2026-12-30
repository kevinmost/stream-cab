import { type KeyboardEvent, type ReactNode, useRef } from "react";

export type CabTab = "setup" | "storage" | "recording" | "tools";

const TABS: { id: CabTab; label: string }[] = [
  { id: "setup", label: "Setup" },
  { id: "storage", label: "Storage" },
  { id: "recording", label: "Recording" },
  { id: "tools", label: "Tools" },
];

const tabID = (cabID: string, tab: CabTab) => `${tab}-tab-${cabID}`;
export const cabPanelID = (cabID: string, tab: CabTab) => `${tab}-${cabID}`;

export function CabTabList({
  cabID,
  tab,
  onTab,
  attention,
}: {
  cabID: string;
  tab: CabTab;
  onTab: (tab: CabTab) => void;
  /** Tabs with something that needs a look, and what it is. */
  attention: Partial<Record<CabTab, string>>;
}) {
  const listRef = useRef<HTMLDivElement | null>(null);

  const onKeyDown = (e: KeyboardEvent) => {
    const at = TABS.findIndex((t) => t.id === tab);
    const to = {
      ArrowRight: (at + 1) % TABS.length,
      ArrowLeft: (at + TABS.length - 1) % TABS.length,
      Home: 0,
      End: TABS.length - 1,
    }[e.key];
    if (to === undefined) return;
    e.preventDefault();
    onTab(TABS[to].id);
    listRef.current?.querySelectorAll<HTMLElement>('[role="tab"]')[to]?.focus();
  };

  return (
    <div
      ref={listRef}
      role="tablist"
      aria-label="Cab settings"
      onKeyDown={onKeyDown}
      className="-mx-4 flex border-b border-border px-2 sm:-mx-5 sm:px-3"
    >
      {TABS.map(({ id, label }) => (
        <button
          key={id}
          type="button"
          role="tab"
          id={tabID(cabID, id)}
          aria-selected={tab === id}
          aria-controls={cabPanelID(cabID, id)}
          tabIndex={tab === id ? 0 : -1}
          onClick={() => onTab(id)}
          className={`-mb-px inline-flex min-h-11 items-center gap-2 border-b-2 px-2.5 text-sm font-medium transition focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent sm:px-3 ${
            tab === id ? "border-ink text-ink" : "border-transparent text-muted hover:text-ink"
          }`}
        >
          {label}
          {attention[id] ? (
            <>
              <span className="h-2 w-2 rounded-full bg-warn" aria-hidden="true" />
              <span className="sr-only">({attention[id]})</span>
            </>
          ) : null}
        </button>
      ))}
    </div>
  );
}

/** Stays mounted while hidden, so that a running test keeps its result. */
export function CabTabPanel({
  cabID,
  id,
  tab,
  children,
}: {
  cabID: string;
  id: CabTab;
  tab: CabTab;
  children: ReactNode;
}) {
  return (
    <div
      role="tabpanel"
      id={cabPanelID(cabID, id)}
      aria-labelledby={tabID(cabID, id)}
      hidden={tab !== id}
      className="scroll-mt-16"
    >
      {children}
    </div>
  );
}
