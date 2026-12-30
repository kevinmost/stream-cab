import {
  type FocusEvent as ReactFocusEvent,
  type PointerEvent as ReactPointerEvent,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { formatClockTime, scrollBehavior } from "../lib/hub";
import type { PlayTimeline } from "../types";
import {
  buildPlayTimelineTicks,
  formatPlaySpanDuration,
  formatPlaySpanTooltip,
  type LayoutPlaySpan,
  layoutPlayTimelineSpans,
  summarizePlayTimelinePlayers,
} from "./playTimelineMath";
import { TimelineHoverCard } from "./TimelineHoverCard";
import {
  LANE_LABEL_SIZE,
  computeLaneLabelPlacements,
  formatShortPlayerLabel,
  getPlayerColor,
  playerBadge,
  playerColorKey,
} from "./timelinePlayerStyle";

export interface PlayTimelineBarProps {
  timeline: PlayTimeline;
  timezone: string;
  offline?: boolean;
  /** True when tapping a block toggles its tooltip. */
  interactive?: boolean;
}

interface AnchorState {
  key: string;
  anchorX: number;
}

/** Room that the "Now" label and half of a clock label need. */
const NOW_LABEL_PX = 60;

function rawSpanLabel(item: LayoutPlaySpan): string {
  return item.span.label?.trim() || (item.span.basic_mode ? "Basic Mode" : `P${item.side}`);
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
  const playerSummaries = useMemo(
    () => summarizePlayTimelinePlayers(layout, timeline.anonymized),
    [layout, timeline.anonymized],
  );
  const hasSpans = layout.lanes[1].length > 0 || layout.lanes[2].length > 0;
  const hours = Math.max(1, Math.round(layout.spanMs / 3_600_000));

  const [hovered, setHovered] = useState<AnchorState | null>(null);
  const [selected, setSelected] = useState<AnchorState | null>(null);
  const [hoveredPlayerKey, setHoveredPlayerKey] = useState<string | null>(null);
  const [pinnedPlayerKey, setPinnedPlayerKey] = useState<string | null>(null);
  const [scrolledBack, setScrolledBack] = useState(false);
  const [viewportPx, setViewportPx] = useState(640);
  const [rootWidthPx, setRootWidthPx] = useState(680);

  const rootRef = useRef<HTMLDivElement | null>(null);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const mountedRef = useRef(false);
  const pinnedToLiveRef = useRef(true);
  const prevWindowEndRef = useRef(0);
  const dragRef = useRef<{ pointerId: number; startX: number; startScrollLeft: number } | null>(
    null,
  );
  const didDragRef = useRef(false);

  const activePlayerKey = hoveredPlayerKey ?? pinnedPlayerKey;
  const activeCardState = hovered ?? selected;

  const spanLookup = useMemo(() => {
    const map = new Map<string, LayoutPlaySpan>();
    for (const item of [...layout.lanes[1], ...layout.lanes[2]]) {
      map.set(item.key, item);
    }
    return map;
  }, [layout]);

  const activeCardItem = activeCardState ? spanLookup.get(activeCardState.key) ?? null : null;

  const canvasPx = (layout.canvasWidthPct / 100) * Math.max(1, viewportPx);

  const lanePlacements = useMemo(() => {
    if (timeline.anonymized) {
      return { 1: [], 2: [] };
    }
    return {
      1: computeLaneLabelPlacements(
        layout.lanes[1].map((item) => ({
          leftPct: item.leftPct,
          widthPct: item.widthPct,
          displayLabel: formatShortPlayerLabel(rawSpanLabel(item)),
        })),
        canvasPx,
        LANE_LABEL_SIZE,
      ),
      2: computeLaneLabelPlacements(
        layout.lanes[2].map((item) => ({
          leftPct: item.leftPct,
          widthPct: item.widthPct,
          displayLabel: formatShortPlayerLabel(rawSpanLabel(item)),
        })),
        canvasPx,
        LANE_LABEL_SIZE,
      ),
    };
  }, [canvasPx, layout, timeline.anonymized]);

  useEffect(() => {
    const rootEl = rootRef.current;
    const scrollEl = scrollRef.current;
    const measure = () => {
      if (scrollEl && scrollEl.clientWidth > 0) setViewportPx(scrollEl.clientWidth);
      if (rootEl && rootEl.clientWidth > 0) setRootWidthPx(rootEl.clientWidth);
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    if (rootEl) ro.observe(rootEl);
    if (scrollEl) ro.observe(scrollEl);
    return () => ro.disconnect();
  }, []);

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
    if (!selected && !hovered) return;
    const onPointerDown = (e: PointerEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setSelected(null);
        setHovered(null);
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setSelected(null);
        setHovered(null);
      }
    };
    document.addEventListener("pointerdown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [hovered, selected]);

  const computeAnchorX = (el: HTMLElement): number => {
    const rootRect = rootRef.current?.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    if (!rootRect) return 0;
    return rect.left + rect.width / 2 - rootRect.left;
  };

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
      setHovered(null);
      setSelected(null);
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
    el.scrollTo({ left: maxScroll, behavior: scrollBehavior() });
  };

  const scrollToSpanIfHidden = (leftPct: number, widthPct: number) => {
    const el = scrollRef.current;
    if (!el || el.scrollWidth <= el.clientWidth) return;
    const startPx = (leftPct / 100) * el.scrollWidth;
    const endPx = ((leftPct + widthPct) / 100) * el.scrollWidth;
    const visStart = el.scrollLeft;
    const visEnd = visStart + el.clientWidth;
    if (endPx >= visStart && startPx <= visEnd) return;
    const centerPx = (startPx + endPx) / 2;
    const maxScroll = Math.max(0, el.scrollWidth - el.clientWidth);
    el.scrollTo({
      left: Math.min(maxScroll, Math.max(0, centerPx - el.clientWidth / 2)),
      behavior: scrollBehavior(),
    });
  };

  const activeCardDetails = useMemo(() => {
    if (!activeCardItem || !activeCardState) return null;
    const startLabel = formatClockTime(Date.parse(activeCardItem.span.start_time), timezone, false);
    const endLabel = formatClockTime(Date.parse(activeCardItem.span.end_time), timezone, false);
    const dur = formatPlaySpanDuration(activeCardItem.span.start_time, activeCardItem.span.end_time);
    if (timeline.anonymized) {
      return {
        title: `P${activeCardItem.side} active`,
        subtitle: dur ? `${startLabel}–${endLabel} · ${dur}` : `${startLabel}–${endLabel}`,
        dotClass: "bg-emerald-400",
        badge: undefined as string | undefined,
      };
    }
    const label = rawSpanLabel(activeCardItem);
    const color = getPlayerColor({
      label,
      mapped: activeCardItem.span.mapped,
      isMe: activeCardItem.span.is_me,
      basicMode: activeCardItem.span.basic_mode,
    });
    const badge = playerBadge({
      label,
      mapped: activeCardItem.span.mapped,
      isMe: activeCardItem.span.is_me,
      basicMode: activeCardItem.span.basic_mode,
    });
    return {
      title: label,
      subtitle: dur
        ? `P${activeCardItem.side} · ${startLabel}–${endLabel} · ${dur}`
        : `P${activeCardItem.side} · ${startLabel}–${endLabel}`,
      dotClass: color.dot,
      badge,
    };
  }, [activeCardItem, activeCardState, timeline.anonymized, timezone]);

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
      {activeCardDetails && activeCardState ? (
        <TimelineHoverCard
          anchorX={activeCardState.anchorX}
          containerWidth={rootWidthPx}
          title={activeCardDetails.title}
          badge={activeCardDetails.badge}
          subtitle={activeCardDetails.subtitle}
          dotClass={activeCardDetails.dotClass}
          onDismiss={
            !hovered && selected ? () => setSelected(null) : undefined
          }
        />
      ) : null}

      <div className="relative flex overflow-hidden rounded-md border border-border/80 bg-bg/85">
        {/* Fixed lane labels */}
        <div className="flex shrink-0 flex-col border-r border-border/60 bg-bg/95 py-1.5 pl-2 pr-1.5">
          <span className="flex h-5 items-center text-[11px] font-semibold leading-none text-subtle">
            P1
          </span>
          <span className="flex h-5 items-center text-[11px] font-semibold leading-none text-subtle">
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
                    {layout.lanes[side].map((item, idx) => {
                      const tooltip = formatPlaySpanTooltip(item.span, timeline.anonymized, timezone);
                      const fullLabel = rawSpanLabel(item);
                      const shortLabel = formatShortPlayerLabel(fullLabel) || fullLabel;
                      const pKey = playerColorKey({
                        label: fullLabel,
                        isMe: item.span.is_me,
                        basicMode: item.span.basic_mode,
                        anonymized: timeline.anonymized,
                      });
                      const color = getPlayerColor({
                        label: fullLabel,
                        mapped: item.span.mapped,
                        isMe: item.span.is_me,
                        basicMode: item.span.basic_mode,
                        anonymized: timeline.anonymized,
                      });
                      const placement = lanePlacements[side][idx];
                      const isActiveSpan = activeCardState?.key === item.key;
                      const isPeeked =
                        !timeline.anonymized &&
                        isActiveSpan &&
                        Boolean(placement) &&
                        placement.mode !== "inside";
                      const dimmed = Boolean(activePlayerKey) && activePlayerKey !== pKey;
                      const emphasized = Boolean(activePlayerKey) && activePlayerKey === pKey;

                      const padClass = isPeeked
                        ? "px-1.5"
                        : placement?.mode === "inside-tight"
                          ? "px-0.5"
                          : placement?.mode === "inside"
                            ? "px-1.5"
                            : "px-0";

                      const cls = `absolute inset-y-0 flex items-center rounded-sm border text-left transition-opacity ${padClass} ${
                        isPeeked
                          ? `z-20 overflow-hidden shadow-float ${color.barPeek}`
                          : `overflow-clip ${color.bar} ${color.barHover}`
                      } ${dimmed ? "opacity-25" : ""} ${
                        emphasized ? "brightness-115 ring-1 ring-white/80" : ""
                      } ${isActiveSpan && !isPeeked ? "z-10 ring-1 ring-white/85" : ""}`;

                      const style =
                        isPeeked && placement
                          ? placement.peekAnchor === "right"
                            ? {
                                right: `${Math.max(0, 100 - (item.leftPct + item.widthPct))}%`,
                                left: "auto",
                                width: "auto",
                                minWidth: `${item.widthPct}%`,
                                maxWidth: "200px",
                              }
                            : {
                                left: `${item.leftPct}%`,
                                width: "auto",
                                minWidth: `${item.widthPct}%`,
                                maxWidth: "200px",
                              }
                          : { left: `${item.leftPct}%`, width: `${item.widthPct}%` };

                      const showInsideLabel =
                        !timeline.anonymized &&
                        (isPeeked ||
                          placement?.mode === "inside" ||
                          placement?.mode === "inside-tight");

                      const labelNode = showInsideLabel ? (
                        <span
                          className={
                            isPeeked
                              ? "whitespace-nowrap text-[11px] font-medium leading-none"
                              : "sticky left-0 max-w-full truncate text-[11px] font-medium leading-3.5"
                          }
                        >
                          {shortLabel}
                        </span>
                      ) : null;

                      const spillNode =
                        !timeline.anonymized &&
                        !isPeeked &&
                        placement &&
                        (placement.mode === "outside-right" || placement.mode === "outside-left") ? (
                          <span
                            aria-hidden="true"
                            className={`pointer-events-none absolute top-1/2 -translate-y-1/2 truncate text-[11px] font-medium leading-3.5 transition-opacity ${color.spillText} ${
                              dimmed ? "opacity-25" : ""
                            }`}
                            style={
                              placement.mode === "outside-right"
                                ? {
                                    left: `calc(${item.leftPct + item.widthPct}% + 4px)`,
                                    maxWidth: `${placement.maxWidthPx}px`,
                                  }
                                : {
                                    right: `calc(${Math.max(0, 100 - item.leftPct)}% + 4px)`,
                                    maxWidth: `${placement.maxWidthPx}px`,
                                  }
                            }
                          >
                            {shortLabel}
                          </span>
                        ) : null;

                      const onEnter = (e: ReactPointerEvent<HTMLElement>) => {
                        if (e.pointerType === "touch" || didDragRef.current) return;
                        setHovered({ key: item.key, anchorX: computeAnchorX(e.currentTarget) });
                      };
                      const onLeave = (e: ReactPointerEvent<HTMLElement>) => {
                        if (e.pointerType === "touch") return;
                        setHovered((prev) => (prev?.key === item.key ? null : prev));
                      };
                      const onFocus = (e: ReactFocusEvent<HTMLElement>) => {
                        setHovered({ key: item.key, anchorX: computeAnchorX(e.currentTarget) });
                      };
                      const onBlur = () => {
                        setHovered((prev) => (prev?.key === item.key ? null : prev));
                      };

                      if (interactive) {
                        const isSelected = selected?.key === item.key;
                        return (
                          <div key={item.key} className="contents">
                            <button
                              type="button"
                              aria-label={tooltip}
                              aria-pressed={isSelected}
                              onPointerEnter={onEnter}
                              onPointerLeave={onLeave}
                              onFocus={onFocus}
                              onBlur={onBlur}
                              onClick={(e) => {
                                if (didDragRef.current) return;
                                const anchorX = computeAnchorX(e.currentTarget);
                                setSelected((prev) =>
                                  prev?.key === item.key ? null : { key: item.key, anchorX },
                                );
                              }}
                              className={`${cls} cursor-pointer focus:outline-none focus-visible:ring-1 focus-visible:ring-white`}
                              style={style}
                            >
                              {labelNode}
                            </button>
                            {spillNode}
                          </div>
                        );
                      }

                      return (
                        <div key={item.key} className="contents">
                          <span
                            aria-label={tooltip}
                            onPointerEnter={onEnter}
                            onPointerLeave={onLeave}
                            className={cls}
                            style={style}
                          >
                            {labelNode}
                          </span>
                          {spillNode}
                        </div>
                      );
                    })}
                  </div>
                </div>
              ))}

              {/* Time axis */}
              <div className="relative mt-1 h-3.5 text-[11px] leading-none tabular-nums text-subtle">
                {ticks.map((tick) =>
                  // Leave out ticks that would run into the lane labels or "Now".
                  tick.leftPct < 2 || ((100 - tick.leftPct) / 100) * canvasPx < NOW_LABEL_PX ? null : (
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
              className="absolute right-1.5 top-1.5 z-10 cursor-pointer rounded-sm border border-border-strong bg-elevated px-2 py-0.5 text-[11px] font-medium text-ink shadow-float transition hover:bg-border"
            >
              Back to now
            </button>
          ) : null}
        </div>
      </div>

      {!timeline.anonymized && playerSummaries.length > 0 ? (
        <div
          role="group"
          aria-label="Highlight player"
          className="flex items-center gap-1 overflow-x-auto pt-1.5 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
        >
          {playerSummaries.map((summary) => {
            const color = getPlayerColor({
              label: summary.label,
              mapped: summary.mapped,
              isMe: summary.isMe,
              basicMode: summary.basicMode,
            });
            const isPinned = pinnedPlayerKey === summary.key;
            return (
              <button
                key={summary.key}
                type="button"
                aria-pressed={isPinned}
                onPointerEnter={(e) => {
                  if (e.pointerType === "touch") return;
                  setHoveredPlayerKey(summary.key);
                }}
                onPointerLeave={(e) => {
                  if (e.pointerType === "touch") return;
                  setHoveredPlayerKey((prev) => (prev === summary.key ? null : prev));
                }}
                onFocus={() => setHoveredPlayerKey(summary.key)}
                onBlur={() => setHoveredPlayerKey((prev) => (prev === summary.key ? null : prev))}
                onClick={() => {
                  setPinnedPlayerKey((prev) => {
                    if (prev === summary.key) return null;
                    scrollToSpanIfHidden(summary.latestLeftPct, summary.latestWidthPct);
                    return summary.key;
                  });
                }}
                className={`inline-flex shrink-0 cursor-pointer items-center gap-1.5 rounded-sm border px-2 py-0.5 text-[11px] font-medium leading-tight transition ${
                  isPinned ? color.chipActive : color.chipIdle
                }`}
              >
                <span className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`} aria-hidden="true" />
                <span className="max-w-[140px] truncate">
                  {summary.shortLabel}
                  {summary.isMe && summary.shortLabel !== "You" ? <span className="ml-1 opacity-75">(you)</span> : null}
                </span>
              </button>
            );
          })}
        </div>
      ) : null}
    </div>
  );
}
