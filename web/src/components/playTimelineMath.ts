import { formatClockTime, formatSpanDuration } from "../lib/hub";
import type { PlayTimeline, PlayTimelineSpan } from "../types";
import { formatShortPlayerLabel, playerColorKey } from "./timelinePlayerStyle";

export const PLAY_TIMELINE_ACTIVE_WINDOW_MS = 2 * 60_000;
export const PLAY_TIMELINE_VIEWPORT_MS = 60 * 60_000;
const TICK_INTERVAL_MS = 15 * 60_000;
const HOUR_MS = 60 * 60_000;
const NOW_GUARD_MS = 5 * 60_000;
const MIN_SPAN_WIDTH_PCT = 1.2;

export interface LayoutPlaySpan {
  key: string;
  side: 1 | 2;
  startMs: number;
  endMs: number;
  leftPct: number;
  widthPct: number;
  /** Width of this span as a percentage of one 1-hour viewport. */
  viewportWidthPct: number;
  span: PlayTimelineSpan;
}

export interface PlayTimelineLayout {
  windowStartMs: number;
  windowEndMs: number;
  spanMs: number;
  /** Inner scrollable canvas width as a percentage of the viewport (100 = fits with no scroll). */
  canvasWidthPct: number;
  lanes: { 1: LayoutPlaySpan[]; 2: LayoutPlaySpan[] };
}

export interface PlayTimelineTick {
  ms: number;
  leftPct: number;
  label: string;
  major: boolean;
}

function clamp(v: number, min: number, max: number): number {
  if (v < min) return min;
  if (v > max) return max;
  return v;
}

export function layoutPlayTimelineSpans(timeline: PlayTimeline): PlayTimelineLayout {
  const windowStartMs = Date.parse(timeline.window_start);
  const windowEndMs = Date.parse(timeline.window_end);
  const spanMs =
    Number.isFinite(windowStartMs) && Number.isFinite(windowEndMs)
      ? Math.max(0, windowEndMs - windowStartMs)
      : 0;
  const lanes: { 1: LayoutPlaySpan[]; 2: LayoutPlaySpan[] } = { 1: [], 2: [] };
  if (spanMs <= 0) {
    return { windowStartMs: 0, windowEndMs: 0, spanMs: 0, canvasWidthPct: 100, lanes };
  }

  const viewportMs = Math.min(spanMs, PLAY_TIMELINE_VIEWPORT_MS);
  const canvasWidthPct = Math.max(100, (spanMs / PLAY_TIMELINE_VIEWPORT_MS) * 100);
  const minWidthPct = (MIN_SPAN_WIDTH_PCT * viewportMs) / spanMs;

  timeline.spans.forEach((span, idx) => {
    if (span.side !== 1 && span.side !== 2) return;
    const rawStart = Date.parse(span.start_time);
    const rawEnd = Date.parse(span.end_time);
    if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
    if (rawEnd <= windowStartMs || rawStart >= windowEndMs) return;

    const startMs = clamp(rawStart, windowStartMs, windowEndMs);
    const endMs = clamp(rawEnd, windowStartMs, windowEndMs);
    if (endMs <= startMs) return;

    const rawLeftPct = ((startMs - windowStartMs) / spanMs) * 100;
    const rawWidthPct = ((endMs - startMs) / spanMs) * 100;
    const widthPct = Math.min(100 - rawLeftPct, Math.max(minWidthPct, rawWidthPct));
    const leftPct = clamp(rawLeftPct, 0, Math.max(0, 100 - widthPct));
    const viewportWidthPct = ((endMs - startMs) / PLAY_TIMELINE_VIEWPORT_MS) * 100;

    lanes[span.side].push({
      key: `p${span.side}-${idx}-${span.start_time}`,
      side: span.side,
      startMs,
      endMs,
      leftPct,
      widthPct,
      viewportWidthPct,
      span,
    });
  });

  const byStart = (a: LayoutPlaySpan, b: LayoutPlaySpan) =>
    a.startMs - b.startMs || a.endMs - b.endMs;
  lanes[1].sort(byStart);
  lanes[2].sort(byStart);

  return { windowStartMs, windowEndMs, spanMs, canvasWidthPct, lanes };
}

export interface ActivePadPlayer {
  side: 1 | 2;
  label: string;
  shortLabel: string;
  basicMode: boolean;
  isMe: boolean;
  mapped: boolean;
}

export function getActiveOnPadPlayers(timeline?: PlayTimeline): ActivePadPlayer[] {
  if (!timeline || timeline.anonymized || timeline.spans.length === 0) return [];
  const windowEndMs = Date.parse(timeline.window_end);
  if (!Number.isFinite(windowEndMs)) return [];
  const cutoff = windowEndMs - PLAY_TIMELINE_ACTIVE_WINDOW_MS;

  const latestBySide: { 1?: { endMs: number; span: PlayTimelineSpan }; 2?: { endMs: number; span: PlayTimelineSpan } } = {};
  for (const sp of timeline.spans) {
    if (sp.side !== 1 && sp.side !== 2) continue;
    const endMs = Date.parse(sp.end_time);
    if (!Number.isFinite(endMs) || endMs < cutoff) continue;
    const prev = latestBySide[sp.side];
    if (!prev || endMs > prev.endMs) {
      latestBySide[sp.side] = { endMs, span: sp };
    }
  }

  const active = ([1, 2] as const)
    .map((side) => latestBySide[side])
    .filter((entry): entry is { endMs: number; span: PlayTimelineSpan } => Boolean(entry));
  if (active.length === 0) return [];

  if (active.every((entry) => Boolean(entry.span.basic_mode))) {
    return [
      {
        side: 1,
        label: "Basic Mode",
        shortLabel: "Basic Mode",
        basicMode: true,
        isMe: false,
        mapped: false,
      },
    ];
  }

  const seen = new Set<string>();
  const out: ActivePadPlayer[] = [];
  for (const { span } of active) {
    const basicMode = Boolean(span.basic_mode);
    const label = span.label?.trim() || (basicMode ? "Basic Mode" : `P${span.side}`);
    const dedupeKey = label.toLowerCase();
    if (seen.has(dedupeKey)) continue;
    seen.add(dedupeKey);
    out.push({
      side: span.side,
      label,
      shortLabel: formatShortPlayerLabel(label) || label,
      basicMode,
      isMe: Boolean(span.is_me),
      mapped: Boolean(span.mapped),
    });
  }
  return out;
}

export interface PlayTimelinePlayerSummary {
  key: string;
  label: string;
  shortLabel: string;
  mapped: boolean;
  isMe: boolean;
  basicMode: boolean;
  count: number;
  latestEndMs: number;
  latestLeftPct: number;
  latestWidthPct: number;
}

export function summarizePlayTimelinePlayers(
  layout: PlayTimelineLayout,
  anonymized: boolean,
): PlayTimelinePlayerSummary[] {
  if (anonymized) return [];
  const map = new Map<string, PlayTimelinePlayerSummary>();
  for (const item of [...layout.lanes[1], ...layout.lanes[2]]) {
    const basicMode = Boolean(item.span.basic_mode);
    const rawLabel = item.span.label?.trim() || (basicMode ? "Basic Mode" : `P${item.side}`);
    const isMe = Boolean(item.span.is_me);
    const mapped = Boolean(item.span.mapped);
    const key = playerColorKey({ label: rawLabel, isMe, basicMode });
    const existing = map.get(key);
    if (!existing) {
      map.set(key, {
        key,
        label: rawLabel,
        shortLabel: formatShortPlayerLabel(rawLabel) || rawLabel,
        mapped,
        isMe,
        basicMode,
        count: 1,
        latestEndMs: item.endMs,
        latestLeftPct: item.leftPct,
        latestWidthPct: item.widthPct,
      });
    } else {
      existing.count += 1;
      existing.mapped = existing.mapped || mapped;
      if (item.endMs >= existing.latestEndMs) {
        existing.latestEndMs = item.endMs;
        existing.latestLeftPct = item.leftPct;
        existing.latestWidthPct = item.widthPct;
        existing.label = rawLabel;
        existing.shortLabel = formatShortPlayerLabel(rawLabel) || rawLabel;
      }
    }
  }

  return Array.from(map.values()).sort((a, b) => {
    if (a.isMe !== b.isMe) return a.isMe ? -1 : 1;
    if (a.basicMode !== b.basicMode) return a.basicMode ? 1 : -1;
    return b.latestEndMs - a.latestEndMs;
  });
}

export function formatPlaySpanDuration(startIso: string, endIso: string): string {
  const startMs = Date.parse(startIso);
  const endMs = Date.parse(endIso);
  if (!Number.isFinite(startMs) || !Number.isFinite(endMs) || endMs <= startMs) return "";
  return formatSpanDuration((endMs - startMs) / 1000);
}

export function buildPlayTimelineTicks(
  windowStartMs: number,
  windowEndMs: number,
  timezone: string,
): PlayTimelineTick[] {
  const spanMs = windowEndMs - windowStartMs;
  if (!Number.isFinite(spanMs) || spanMs <= 0) return [];
  const firstTick = Math.ceil(windowStartMs / TICK_INTERVAL_MS) * TICK_INTERVAL_MS;
  const maxTick = windowEndMs - NOW_GUARD_MS;
  const ticks: PlayTimelineTick[] = [];
  for (let ms = firstTick; ms <= maxTick; ms += TICK_INTERVAL_MS) {
    ticks.push({
      ms,
      leftPct: ((ms - windowStartMs) / spanMs) * 100,
      label: formatClockTime(ms, timezone, false),
      major: ms % HOUR_MS === 0,
    });
  }
  return ticks;
}

export function isCabRecentlyActive(timeline?: PlayTimeline): boolean {
  if (!timeline || timeline.spans.length === 0) return false;
  const windowEndMs = Date.parse(timeline.window_end);
  if (!Number.isFinite(windowEndMs)) return false;
  const cutoff = windowEndMs - PLAY_TIMELINE_ACTIVE_WINDOW_MS;
  return timeline.spans.some((sp) => {
    const endMs = Date.parse(sp.end_time);
    return Number.isFinite(endMs) && endMs >= cutoff;
  });
}

export function formatPlaySpanTooltip(
  span: PlayTimelineSpan,
  anonymized: boolean,
  timezone: string,
): string {
  const startLabel = formatClockTime(Date.parse(span.start_time), timezone, false);
  const endLabel = formatClockTime(Date.parse(span.end_time), timezone, false);
  const who = anonymized
    ? `P${span.side} active`
    : span.label || (span.basic_mode ? "Basic Mode" : `P${span.side}`);
  return `${who} · ${startLabel}–${endLabel}`;
}
