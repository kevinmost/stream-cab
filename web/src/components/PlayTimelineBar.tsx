import {
  type PointerEvent as ReactPointerEvent,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import type { PlayTimeline } from "../types";
import {
  buildPlayTimelineTicks,
  formatPlaySpanTooltip,
  type LayoutPlaySpan,
  layoutPlayTimelineSpans,
} from "./playTimelineMath";

export interface PlayTimelineBarProps {
  timeline: PlayTimeline;
  timezone: string;
  offline?: boolean;
  /** True when tapping a block toggles its tooltip. */
  interactive?: boolean;
}

export function PlayTimelineBar({
  timeline,
  timezone,
  offline = false,
  interactive = false,
}: PlayTimelineBarProps) {
  const layout = useMemo(() => layoutPlayTimelineSpans(timeline), [timeline]);
  const ticks = useMemo(
    () => buildPlayTimelineTicks(layout.windowStartMs, layout.windowEndMs, timezone),
    [layout.windowStartMs, layout.windowEndMs, timezone],
  );
  const hasSpans = layout.lanes[1].length > 0 || layout.lanes[2].length > 0;
  const hours = Math.max(1, Math.round(layout.spanMs / 3_600_000));

  const [selectedKey, setSelectedKey] = useState<string | null>(null);
  const [scrolledBack, setScrolledBack] = useState(false);

  const rootRef = useRef<HTMLDivElement | null>(null);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const mountedRef = useRef(false);
  const pinnedToLiveRef = useRef(true);
  const prevWindowEndRef = useRef(0);
  const dragRef = useRef<{ pointerId: number; startX: number; startScrollLeft: number } | null>(
    null,
  );
  const didDragRef = useRef(false);

  const selectedItem = useMemo(() => {
    if (!selectedKey) return null;
    return (
      layout.lanes[1].find((x) => x.key === selectedKey) ??
      layout.lanes[2].find((x) => x.key === selectedKey) ??
      null
    );
  }, [layout, selectedKey]);

  useLayoutEffect(() => {
    const el = scrollRef.current;
    if (!el || layout.spanMs <= 0) return;
    const maxScroll = Math.max(0, el.scrollWidth - el.clientWidth);
    if (!mountedRef.current || pinnedToLiveRef.current) {
      el.scrollLeft = maxScroll;
      pinnedToLiveRef.current = true;
      setScrolledBack(false);
    } else if (prevWindowEndRef.current > 0 && layout.windowEndMs !== prevWindowEndRef.current) {
      const deltaMs = layout.windowEndMs - prevWindowEndRef.current;
      const shiftPx = (deltaMs / layout.spanMs) * el.scrollWidth;
      el.scrollLeft = Math.min(maxScroll, Math.max(0, el.scrollLeft - shiftPx));
    }
    mountedRef.current = true;
    prevWindowEndRef.current = layout.windowEndMs;
  }, [layout.spanMs, layout.windowEndMs, layout.canvasWidthPct]);

  useEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => {
      if (e.ctrlKey || e.metaKey || Math.abs(e.deltaY) <= Math.abs(e.deltaX)) return;
      const maxScroll = el.scrollWidth - el.clientWidth;
      if (maxScroll <= 0) return;
      const next = Math.min(maxScroll, Math.max(0, el.scrollLeft + e.deltaY));
      if (next === el.scrollLeft) return;
      e.preventDefault();
      el.scrollLeft = next;
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, []);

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

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const distFromLive = el.scrollWidth - el.clientWidth - el.scrollLeft;
    pinnedToLiveRef.current = distFromLive <= 12;
    setScrolledBack(distFromLive > 16);
  };

  const handlePointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.pointerType !== "mouse" || e.button !== 0) return;
    const el = scrollRef.current;
    if (!el) return;
    didDragRef.current = false;
    dragRef.current = {
      pointerId: e.pointerId,
      startX: e.clientX,
      startScrollLeft: el.scrollLeft,
    };
  };

  const handlePointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current;
    const el = scrollRef.current;
    if (!drag || !el || e.pointerId !== drag.pointerId) return;
    const dx = e.clientX - drag.startX;
    if (!didDragRef.current && Math.abs(dx) >= 5) {
      didDragRef.current = true;
      el.setPointerCapture(e.pointerId);
    }
    if (didDragRef.current) {
      el.scrollLeft = drag.startScrollLeft - dx;
    }
  };

  const handlePointerUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current;
    if (!drag || e.pointerId !== drag.pointerId) return;
    if (scrollRef.current?.hasPointerCapture(e.pointerId)) {
      scrollRef.current.releasePointerCapture(e.pointerId);
    }
    dragRef.current = null;
  };

  const jumpToLive = () => {
    const el = scrollRef.current;
    if (!el) return;
    pinnedToLiveRef.current = true;
    const maxScroll = Math.max(0, el.scrollWidth - el.clientWidth);
    el.scrollTo({ left: maxScroll, behavior: "smooth" });
  };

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
      aria-label={
        timeline.anonymized
          ? `Activity over the last ${hours} hours`
          : `Play timeline over the last ${hours} hours`
      }
    >
      <div className="relative flex overflow-hidden rounded-lg border border-border/80 bg-bg/85">
        {/* Fixed lane labels */}
        <div className="flex shrink-0 flex-col border-r border-border/60 bg-bg/95 py-1.5 pl-2 pr-1.5">
          <span className="flex h-5 items-center font-mono text-[9px] font-semibold leading-none text-subtle">
            P1
          </span>
          <span className="flex h-5 items-center font-mono text-[9px] font-semibold leading-none text-subtle">
            P2
          </span>
          <span className="mt-1 h-3.5" aria-hidden="true" />
        </div>

        {/* Visible viewport wrapper for overlays and scrollable track */}
        <div className="relative min-w-0 flex-1">
          <div
            ref={scrollRef}
            onScroll={handleScroll}
            onPointerDown={handlePointerDown}
            onPointerMove={handlePointerMove}
            onPointerUp={handlePointerUp}
            onPointerCancel={handlePointerUp}
            className="w-full min-w-0 cursor-grab touch-pan-x select-none overflow-x-auto [scrollbar-width:none] active:cursor-grabbing [&::-webkit-scrollbar]:hidden"
          >
            <div
              className="relative py-1.5"
              style={{ width: `${layout.canvasWidthPct}%`, minWidth: "100%" }}
            >
              {/* Tick grid hairlines */}
              {ticks.map((tick) => (
                <div
                  key={tick.ms}
                  aria-hidden="true"
                  className={`pointer-events-none absolute inset-y-0 w-px ${
                    tick.major ? "bg-border/75" : "bg-border/35"
                  }`}
                  style={{ left: `${tick.leftPct}%` }}
                />
              ))}

              {([1, 2] as const).map((side) => (
                <div key={side} className="relative flex h-5 items-center">
                  <div className="relative h-4 w-full">
                    {layout.lanes[side].map((item) => {
                      const tooltip = formatPlaySpanTooltip(item.span, timeline.anonymized, timezone);
                      const cls = `absolute inset-y-0 flex items-center overflow-hidden rounded-[3px] border px-1.5 text-left ${spanClasses(item)}`;
                      const style = { left: `${item.leftPct}%`, width: `${item.widthPct}%` };
                      const label =
                        !timeline.anonymized && item.span.label && item.viewportWidthPct >= 5 ? (
                          <span className="truncate text-[10px] font-medium leading-none">
                            {item.span.label}
                          </span>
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
                            onClick={() => {
                              if (didDragRef.current) return;
                              setSelectedKey((prev) => (prev === item.key ? null : item.key));
                            }}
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

              {/* Time axis */}
              <div className="relative mt-1 h-3.5 font-mono text-[10px] leading-none text-subtle">
                {ticks.map((tick) =>
                  tick.leftPct < 2 ? null : (
                    <span
                      key={tick.ms}
                      className={`absolute top-0 -translate-x-1/2 whitespace-nowrap ${
                        tick.major ? "text-muted" : ""
                      }`}
                      style={{ left: `${tick.leftPct}%` }}
                    >
                      {tick.label}
                    </span>
                  ),
                )}
                <span className="absolute right-1 top-0 whitespace-nowrap font-semibold text-muted">
                  Now
                </span>
              </div>
            </div>
          </div>

          {!hasSpans && !offline ? (
            <span className="pointer-events-none absolute inset-x-0 top-1.5 flex h-10 items-center justify-center text-[11px] font-medium text-subtle">
              No recent play
            </span>
          ) : null}

          {scrolledBack ? (
            <button
              type="button"
              onClick={jumpToLive}
              className="absolute right-1.5 top-1.5 z-10 cursor-pointer rounded-full border border-border-strong bg-surface/95 px-2 py-0.5 text-[10px] font-semibold text-ink shadow-md shadow-black/50 backdrop-blur-xs transition hover:bg-elevated"
            >
              Now →
            </button>
          ) : null}
        </div>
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
