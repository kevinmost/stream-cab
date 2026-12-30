import type { ClipItem } from "../types";
import { formatClockTime } from "./hub";

/** A longer break than this between two clips starts a new session. */
const SESSION_GAP_MS = 90 * 60_000;

type TimedClip = Pick<ClipItem, "start_time" | "duration_sec" | "created_at">;

export interface ClipSession<T> {
  startMs: number;
  endMs: number;
  /** Newest first. */
  clips: T[];
}

/** When the clip was played, not when it was saved. */
export function clipPlayedMs(clip: TimedClip): number {
  const played = Date.parse(clip.start_time);
  return played > 0 ? played : Date.parse(clip.created_at) || 0;
}

/** Splits clips into visits to the arcade, newest first. */
export function groupClipSessions<T extends TimedClip>(clips: readonly T[]): ClipSession<T>[] {
  const sessions: ClipSession<T>[] = [];
  for (const clip of clips.toSorted((a, b) => clipPlayedMs(b) - clipPlayedMs(a))) {
    const startMs = clipPlayedMs(clip);
    const endMs = startMs + Math.max(0, clip.duration_sec) * 1000;
    const last = sessions.at(-1);
    if (last && last.startMs - endMs <= SESSION_GAP_MS) {
      last.startMs = startMs;
      last.endMs = Math.max(last.endMs, endMs);
      last.clips.push(clip);
    } else {
      sessions.push({ startMs, endMs, clips: [clip] });
    }
  }
  return sessions;
}

function dayIn(ms: number, timeZone: string | undefined, opts: Intl.DateTimeFormatOptions): string {
  try {
    return new Intl.DateTimeFormat([], { ...opts, timeZone }).format(ms);
  } catch {
    return new Intl.DateTimeFormat([], opts).format(ms);
  }
}

/** "Today", "Yesterday", or "Monday, Dec 28", by the arcade's calendar. */
export function formatSessionDay(ms: number, timeZone?: string, nowMs = Date.now()): string {
  const key = (at: number) =>
    dayIn(at, timeZone, { year: "numeric", month: "numeric", day: "numeric" });
  if (key(ms) === key(nowMs)) return "Today";
  if (key(ms) === key(nowMs - 24 * 60 * 60_000)) return "Yesterday";
  return dayIn(ms, timeZone, { weekday: "long", month: "short", day: "numeric" });
}

/** "12:31 PM to 1:04 PM", or one time if both are the same. */
export function formatSessionTimes(startMs: number, endMs: number, timeZone?: string): string {
  const [start, end] = [startMs, endMs].map((ms) => formatClockTime(ms, timeZone, false));
  return start === end ? start : `${start} to ${end}`;
}
