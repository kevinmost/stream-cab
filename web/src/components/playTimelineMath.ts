import { formatClockTime } from "../lib/hub";
import type { PlayTimeline, PlayTimelineSpan } from "../types";

export const PLAY_TIMELINE_ACTIVE_WINDOW_MS = 2 * 60_000;
const MIN_SPAN_WIDTH_PCT = 1.2;

export interface LayoutPlaySpan {
  key: string;
  side: 1 | 2;
  startMs: number;
  endMs: number;
  leftPct: number;
  widthPct: number;
  span: PlayTimelineSpan;
}

export interface PlayTimelineLayout {
  windowStartMs: number;
  windowEndMs: number;
  spanMs: number;
  lanes: { 1: LayoutPlaySpan[]; 2: LayoutPlaySpan[] };
}

function clamp(v: number, min: number, max: number): number {
  if (v < min) return min;
  if (v > max) return max;
  return v;
}

export function layoutPlayTimelineSpans(timeline: PlayTimeline): PlayTimelineLayout {
  const windowStartMs = Date.parse(timeline.window_start);
  const windowEndMs = Date.parse(timeline.window_end);
  const spanMs = Number.isFinite(windowStartMs) && Number.isFinite(windowEndMs)
    ? Math.max(0, windowEndMs - windowStartMs)
    : 0;
  const lanes: { 1: LayoutPlaySpan[]; 2: LayoutPlaySpan[] } = { 1: [], 2: [] };
  if (spanMs <= 0) {
    return { windowStartMs: 0, windowEndMs: 0, spanMs: 0, lanes };
  }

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
    const widthPct = Math.min(100 - rawLeftPct, Math.max(MIN_SPAN_WIDTH_PCT, rawWidthPct));
    const leftPct = clamp(rawLeftPct, 0, Math.max(0, 100 - widthPct));

    lanes[span.side].push({
      key: `p${span.side}-${idx}-${span.start_time}`,
      side: span.side,
      startMs,
      endMs,
      leftPct,
      widthPct,
      span,
    });
  });

  return { windowStartMs, windowEndMs, spanMs, lanes };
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
  const who = anonymized ? `P${span.side} active` : span.label || (span.basic_mode ? "Basic Mode" : `P${span.side}`);
  return `${who} · ${startLabel}–${endLabel}`;
}
