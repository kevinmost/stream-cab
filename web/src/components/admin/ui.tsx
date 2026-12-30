import { type ReactNode, useEffect, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../../lib/api";
import { copyToClipboard } from "../../lib/hub";
import type { CommandStatus } from "../../types";
import { MenuList } from "../MenuList";

/** Runs one change, shows its error if it fails, and reloads the page's data. Resolves to whether it worked. */
export type Act = (change: () => Promise<unknown>) => Promise<boolean>;

export function useBusy(act: Act): [boolean, Act] {
  const [busy, setBusy] = useState(false);
  return [
    busy,
    async (change) => {
      setBusy(true);
      try {
        return await act(change);
      } finally {
        setBusy(false);
      }
    },
  ];
}

const BUTTON =
  "inline-flex min-h-11 items-center justify-center rounded-md px-4 text-sm font-medium transition disabled:cursor-not-allowed";
export const primaryButton = `${BUTTON} bg-accent text-on-accent hover:bg-accent-hover disabled:bg-elevated disabled:text-subtle`;
export const plainButton = `${BUTTON} border border-border-strong bg-elevated text-ink hover:bg-border disabled:opacity-50`;
export const warnButton = `${BUTTON} border border-warn/45 bg-warn/15 text-warn-ink hover:bg-warn/25 disabled:opacity-50`;
export const dangerButton = `${BUTTON} border border-danger/40 bg-danger/15 text-danger-ink hover:bg-danger/25 disabled:opacity-50`;
export const cardClass = "rounded-lg border border-border bg-surface";
export const inputClass =
  "min-h-11 w-full rounded-md border border-control bg-bg px-3 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30";

export function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <label className="block min-w-0 space-y-1.5">
      <span className="text-xs font-medium text-muted">{label}</span>
      {children}
    </label>
  );
}

export function SectionHeading({
  id,
  title,
  hint,
  action,
}: {
  id: string;
  title: string;
  hint: string;
  action?: ReactNode;
}) {
  return (
    <div className="flex items-end justify-between gap-3">
      <div className="min-w-0 space-y-0.5">
        <h2 id={id} className="text-base font-semibold text-ink">
          {title}
        </h2>
        <p className="text-xs text-subtle">{hint}</p>
      </div>
      {action}
    </div>
  );
}

export type NoticeTone = "pending" | "ok" | "warn" | "err";

const NOTICE: Record<NoticeTone, string> = {
  pending: "border-border-strong bg-elevated text-ink",
  ok: "border-ok/35 bg-ok/10 text-ok-ink",
  warn: "border-warn/35 bg-warn/10 text-warn-ink",
  err: "border-danger/35 bg-danger/10 text-danger-ink",
};

export function Notice({ tone, children }: { tone: NoticeTone; children: ReactNode }) {
  return (
    <div
      role="status"
      className={`rounded-md border px-3 py-2 text-xs leading-relaxed ${NOTICE[tone]}`}
    >
      {children}
    </div>
  );
}

export function CopyButton({ text, label = "Copy" }: { text: string; label?: string }) {
  const [copied, setCopied] = useState(false);
  const timer = useRef(0);
  useEffect(() => () => window.clearTimeout(timer.current), []);
  return (
    <button
      type="button"
      className={`${plainButton} shrink-0`}
      onClick={async () => {
        if (!(await copyToClipboard(text))) return;
        setCopied(true);
        window.clearTimeout(timer.current);
        timer.current = window.setTimeout(() => setCopied(false), 1500);
      }}
    >
      {copied ? "Copied ✓" : label}
    </button>
  );
}

/** Text to copy, with its button. */
export function CopyRow({ text }: { text: string }) {
  return (
    <div className="flex items-center gap-2">
      <code className="min-w-0 flex-1 rounded-md border border-border bg-bg px-3 py-2.5 font-mono text-xs break-all text-ink">
        {text}
      </code>
      <CopyButton text={text} />
    </div>
  );
}

export function Switch({
  label,
  checked,
  disabled = false,
  onChange,
}: {
  label: string;
  checked: boolean;
  disabled?: boolean;
  onChange: (next: boolean) => Promise<unknown>;
}) {
  // Shows the new position right away, until the page's data catches up.
  const [pending, setPending] = useState<boolean | null>(null);
  const on = pending ?? checked;
  return (
    <button
      type="button"
      role="switch"
      aria-checked={on}
      disabled={disabled || pending !== null}
      onClick={async () => {
        setPending(!checked);
        try {
          await onChange(!checked);
        } finally {
          setPending(null);
        }
      }}
      className="inline-flex min-h-11 items-center gap-2 text-xs font-medium text-ink disabled:opacity-50"
    >
      <span
        aria-hidden="true"
        className={`relative h-6 w-10 shrink-0 rounded-full border transition-colors ${
          on ? "border-accent bg-accent" : "border-control bg-elevated"
        }`}
      >
        <span
          className={`absolute top-0.5 left-0.5 h-4.5 w-4.5 rounded-full transition-transform ${
            on ? "translate-x-4 bg-on-accent" : "bg-muted"
          }`}
        />
      </span>
      {label}
    </button>
  );
}

export interface MenuItem {
  label: string;
  danger?: boolean;
  onSelect: () => void;
}

export function Menu({ label, items }: { label: string; items: MenuItem[] }) {
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement | null>(null);
  const buttonRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: PointerEvent) => {
      if (!rootRef.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", onPointerDown);
    return () => document.removeEventListener("pointerdown", onPointerDown);
  }, [open]);

  return (
    <div ref={rootRef} className="relative shrink-0">
      <button
        ref={buttonRef}
        type="button"
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((prev) => !prev)}
        className="inline-flex h-11 w-11 items-center justify-center rounded-md text-muted transition hover:bg-elevated hover:text-ink"
      >
        <svg viewBox="0 0 20 20" fill="currentColor" aria-hidden="true" className="h-5 w-5">
          <circle cx="4" cy="10" r="1.6" />
          <circle cx="10" cy="10" r="1.6" />
          <circle cx="16" cy="10" r="1.6" />
        </svg>
      </button>
      {open ? (
        <MenuList
          label={label}
          onClose={(returnFocus) => {
            setOpen(false);
            if (returnFocus) buttonRef.current?.focus();
          }}
          className="absolute top-full right-0 z-20 mt-1 w-48 rounded-lg border border-border-strong bg-elevated p-1 shadow-float"
        >
          {items.map((item) => (
            <button
              key={item.label}
              type="button"
              role="menuitem"
              tabIndex={-1}
              onClick={() => {
                setOpen(false);
                buttonRef.current?.focus();
                item.onSelect();
              }}
              className={`flex min-h-11 w-full items-center rounded-sm px-3 text-left text-sm transition hover:bg-border ${
                item.danger ? "text-danger-ink" : "text-ink"
              }`}
            >
              {item.label}
            </button>
          ))}
        </MenuList>
      ) : null}
    </div>
  );
}

const COMMAND_POLL_MS = 750;

/**
 * Follows a cab command until it ends, or until timeoutMs has passed and it is returned unfinished.
 * Resolves to null once the component that asked has gone.
 */
export async function followCommand(
  api: ArcadeAPI,
  first: CommandStatus,
  timeoutMs: number,
  isGone: () => boolean,
  onProgress: (detail: string) => void,
): Promise<CommandStatus | null> {
  const deadline = Date.now() + timeoutMs;
  let command = first;
  let failures = 0;
  while (Date.now() < deadline) {
    if (command.status === "done" || command.status === "failed") return command;
    onProgress(command.status_detail || "Waiting for the cab…");
    await new Promise((resolve) => window.setTimeout(resolve, COMMAND_POLL_MS));
    if (isGone()) return null;
    try {
      command = (await api.getCommand(command.id)).command;
      failures = 0;
    } catch (err) {
      const refused = err instanceof APIError && err.status >= 400 && err.status < 500;
      if (refused || ++failures > 2) throw err;
    }
    if (isGone()) return null;
  }
  return command;
}

export function useIsGone(): () => boolean {
  const gone = useRef(false);
  useEffect(() => {
    gone.current = false;
    return () => {
      gone.current = true;
    };
  }, []);
  return () => gone.current;
}
