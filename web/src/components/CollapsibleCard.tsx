import { type ReactNode, useId, useLayoutEffect, useRef } from "react";
import { formatSpanDuration } from "../lib/hub";
import type { AdminCabSummary, CabView } from "../types";
import { isCabRecentlyActive } from "./playTimelineMath";

export type Tone = "ok" | "warn" | "danger" | "neutral";

export interface Chip {
  label: string;
  tone: Tone;
  /** Draws attention to something that is happening right now. */
  pulse?: boolean;
}

// Only a state that needs someone's attention gets a box.
const CHIP: Record<Tone, string> = {
  ok: "text-muted",
  warn: "rounded-sm border border-warn/35 bg-warn/12 px-2 py-1 text-warn-ink",
  danger: "rounded-sm border border-danger/35 bg-danger/10 px-2 py-1 text-danger-ink",
  neutral: "text-subtle",
};
const DOT: Record<Tone, string> = {
  ok: "bg-ok",
  warn: "bg-warn",
  danger: "bg-danger",
  neutral: "bg-subtle",
};

export function StatusChip({ label, tone, pulse }: Chip) {
  return (
    <span
      className={`inline-flex shrink-0 items-center gap-2 text-xs font-medium tabular-nums ${CHIP[tone]}`}
    >
      <span
        className={`h-2 w-2 rounded-full ${DOT[tone]} ${pulse ? "animate-pulse-dot" : ""}`}
        aria-hidden="true"
      />
      {label}
    </span>
  );
}

/** The one-line state of a cab. */
export function cabStatus(cab: CabView | AdminCabSummary): Chip {
  if (!cab.online) return { label: "Offline", tone: "neutral" };
  if (!cab.obs_connected) return { label: "Online · OBS disconnected", tone: "warn" };
  if (!cab.recording_active) return { label: "Online · Recording off", tone: "warn" };
  const buffered =
    cab.dvr_span_sec > 0 ? ` · ${formatSpanDuration(cab.dvr_span_sec)} buffered` : "";
  return { label: `Recording${buffered}`, tone: "ok", pulse: true };
}

/** Simple activity state for non-Full play timeline cards. */
export function cabActivityStatus(cab: CabView): Chip {
  if (!cab.online) return { label: "Offline", tone: "neutral" };
  if (isCabRecentlyActive(cab.play_timeline)) {
    return { label: "Active", tone: "ok", pulse: true };
  }
  return { label: "Idle", tone: "neutral" };
}

export interface CollapsibleCardProps {
  title: string;
  headerMeta?: ReactNode;
  headerBottom?: ReactNode;
  chips?: Chip[];
  /** Red while open, for things that are hard to undo. */
  danger?: boolean;
  open: boolean;
  onToggle: () => void;
  /** Only mounted while open, so that closing the card stops any video and polling in it. */
  children: ReactNode;
}

export function CollapsibleCard({
  title,
  headerMeta,
  headerBottom,
  chips = [],
  danger = false,
  open,
  onToggle,
  children,
}: CollapsibleCardProps) {
  const panelId = useId();
  const cardRef = useRef<HTMLDivElement | null>(null);

  // Opening a card can close the one above it, which can move this one off the top of the screen.
  useLayoutEffect(() => {
    const el = cardRef.current;
    if (open && el && el.getBoundingClientRect().top < 0) {
      el.scrollIntoView({ block: "start" });
    }
  }, [open]);

  return (
    <div
      ref={cardRef}
      className={`scroll-mt-4 rounded-lg border bg-surface ${
        danger && open ? "border-danger/35" : "border-border"
      }`}
    >
      <h3>
        <button
          type="button"
          aria-expanded={open}
          aria-controls={open ? panelId : undefined}
          onClick={onToggle}
          className={`flex min-h-14 w-full items-center gap-3 px-4 text-left transition sm:px-5 ${
            headerBottom ? "pt-3 pb-2" : "py-3"
          } ${danger && open ? "hover:bg-danger/10" : "hover:bg-elevated/60"} ${
            open || headerBottom ? "rounded-t-lg" : "rounded-lg"
          }`}
        >
          <span className="flex min-w-0 flex-1 flex-col items-start gap-1.5 sm:flex-row sm:items-center sm:justify-between sm:gap-3">
            <span
              className={`max-w-full truncate text-base font-semibold ${
                danger && open ? "text-danger-ink" : "text-ink"
              }`}
            >
              {title}
            </span>
            {headerMeta || chips.length > 0 ? (
              <span className="flex flex-wrap items-center gap-x-4 gap-y-1.5 sm:justify-end">
                {headerMeta}
                {chips.map((chip) => (
                  <StatusChip key={chip.label} {...chip} />
                ))}
              </span>
            ) : null}
          </span>
          <svg
            viewBox="0 0 20 20"
            fill="currentColor"
            aria-hidden="true"
            className={`h-5 w-5 shrink-0 text-muted transition-transform duration-200 ${
              open ? "rotate-180" : ""
            }`}
          >
            <path
              fillRule="evenodd"
              d="M5.22 8.22a.75.75 0 0 1 1.06 0L10 11.94l3.72-3.72a.75.75 0 1 1 1.06 1.06l-4.25 4.25a.75.75 0 0 1-1.06 0L5.22 9.28a.75.75 0 0 1 0-1.06Z"
              clipRule="evenodd"
            />
          </svg>
        </button>
      </h3>
      {headerBottom ? (
        <div className="px-4 pb-3 pt-1 sm:px-5">{headerBottom}</div>
      ) : null}
      {open ? (
        <div id={panelId} className="px-4 pt-1 pb-4 sm:px-5 sm:pb-5">
          {children}
        </div>
      ) : null}
    </div>
  );
}
