import { useEffect, useMemo, useRef, useState } from "react";
import type { PlayTimeline } from "../types";
import {
  formatPlaySpanTooltip,
  type LayoutPlaySpan,
  layoutPlayTimelineSpans,
} from "./playTimelineMath";

export interface PlayTimelineBarProps {
  timeline: PlayTimeline;
  timezone: string;
  offline?: boolean;
  /** True on non-expandable cards so tapping a block toggles its tooltip; false inside Full's button header. */
  interactive?: boolean;
}

export function PlayTimelineBar({
  timeline,
  timezone,
  offline = false,
  interactive = false,
}: PlayTimelineBarProps) {
  const layout = useMemo(() => layoutPlayTimelineSpans(timeline), [timeline]);
  const hasSpans = layout.lanes[1].length > 0 || layout.lanes[2].length > 0;
  const [selectedKey, setSelectedKey] = useState<string | null>(null);
  const rootRef = useRef<HTMLDivElement | null>(null);

  const selectedItem = useMemo(() => {
    if (!selectedKey) return null;
    return (
      layout.lanes[1].find((x) => x.key === selectedKey) ??
      layout.lanes[2].find((x) => x.key === selectedKey) ??
      null
    );
  }, [layout, selectedKey]);

  useEffect(() => {
    if (!interactive || !selectedKey) return;
    const onPointerDown = (e: PointerEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setSelectedKey(null);
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setSelectedKey(null);
    };
    document.addEventListener("pointerdown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [interactive, selectedKey]);

  const spanClasses = (item: LayoutPlaySpan) => {
    if (timeline.anonymized) {
      return "border-emerald-400/45 bg-emerald-500/35";
    }
    if (item.span.is_me) {
      return "border-sky-400/55 bg-sky-500/30 text-sky-100";
    }
    if (item.span.mapped) {
      return "border-emerald-400/45 bg-emerald-500/25 text-emerald-100";
    }
    return "border-border-strong/70 bg-elevated/85 text-muted";
  };

  return (
    <div
      ref={rootRef}
      className={`relative w-full min-w-0 ${offline && hasSpans ? "opacity-60" : ""}`}
      aria-label={timeline.anonymized ? "Activity over the last 2 hours" : "Play timeline over the last 2 hours"}
    >
      <div className="relative overflow-hidden rounded-lg border border-border/80 bg-bg/85 px-1.5 py-1">
        {/* Faint -1h reference hairline */}
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-y-0 left-[calc(1.5rem+(100%-1.875rem)*0.5)] w-px bg-border/60"
        />

        {([1, 2] as const).map((side) => (
          <div key={side} className="relative flex h-4 items-center gap-1.5">
            <span className="w-4 shrink-0 font-mono text-[9px] font-semibold leading-none text-subtle">
              P{side}
            </span>
            <div className="relative h-3.5 min-w-0 flex-1">
              {layout.lanes[side].map((item) => {
                const tooltip = formatPlaySpanTooltip(item.span, timeline.anonymized, timezone);
                const cls = `absolute inset-y-0 flex items-center overflow-hidden rounded-[3px] border px-1 text-left ${spanClasses(item)}`;
                const style = { left: `${item.leftPct}%`, width: `${item.widthPct}%` };
                const label = !timeline.anonymized && item.span.label && item.widthPct >= 6 ? (
                  <span className="truncate text-[10px] font-medium leading-none">{item.span.label}</span>
                ) : null;

                if (interactive) {
                  const isSelected = selectedKey === item.key;
                  return (
                    <button
                      key={item.key}
                      type="button"
                      title={tooltip}
                      aria-label={tooltip}
                      aria-pressed={isSelected}
                      onClick={() => setSelectedKey((prev) => (prev === item.key ? null : item.key))}
                      className={`${cls} cursor-pointer transition hover:brightness-125 focus:outline-none focus-visible:ring-1 focus-visible:ring-white ${
                        isSelected ? "ring-1 ring-white/90" : ""
                      }`}
                      style={style}
                    >
                      {label}
                    </button>
                  );
                }

                return (
                  <span key={item.key} title={tooltip} className={cls} style={style}>
                    {label}
                  </span>
                );
              })}
            </div>
          </div>
        ))}

        {!hasSpans && !offline ? (
          <span className="pointer-events-none absolute inset-0 flex items-center justify-center pl-4 text-[10px] font-medium text-subtle">
            No recent play
          </span>
        ) : null}
      </div>

      <div className="mt-0.5 flex items-center justify-between pl-6 pr-0.5 font-mono text-[9px] leading-none text-subtle">
        <span>-2h</span>
        <span>-1h</span>
        <span>Now</span>
      </div>

      {interactive && selectedItem ? (
        <div
          role="status"
          className="absolute left-0 top-full z-20 mt-1 rounded-lg border border-border-strong bg-surface px-2.5 py-1 text-[11px] font-medium text-ink shadow-lg shadow-black/50"
        >
          {formatPlaySpanTooltip(selectedItem.span, timeline.anonymized, timezone)}
        </div>
      ) : null}
    </div>
  );
}
