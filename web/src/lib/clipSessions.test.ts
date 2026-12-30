import { describe, expect, it } from "vitest";

import { formatSessionDay, groupClipSessions } from "./clipSessions";

const clip = (id: string, start_time: string, created_at = start_time) => ({
  id,
  start_time,
  created_at,
  duration_sec: 120,
});
const ids = (clips: ReturnType<typeof clip>[]) =>
  groupClipSessions(clips).map((s) => s.clips.map((c) => c.id));

describe("clip sessions", () => {
  it("starts a new session after a long break", () => {
    expect(
      ids([
        clip("late", "2026-06-02T01:30:00Z"),
        clip("early", "2026-06-01T20:00:00Z"),
        // 88 minutes after "late" ended, so still the same visit.
        clip("latest", "2026-06-02T03:00:00Z"),
      ]),
    ).toEqual([["latest", "late"], ["early"]]);
  });

  it("puts a clip that was saved later where it was played", () => {
    expect(
      ids([
        clip("second", "2026-06-01T20:10:00Z"),
        clip("saved-by-hand", "2026-06-01T20:05:00Z", "2026-06-01T23:00:00Z"),
        clip("first", "2026-06-01T20:00:00Z"),
      ]),
    ).toEqual([["second", "saved-by-hand", "first"]]);
  });

  it("falls back to the save time, and keeps every clip", () => {
    const clips = [clip("no-start", "", "2026-06-01T20:00:00Z"), clip("no-time", "", "")];
    expect(ids(clips).flat()).toEqual(["no-start", "no-time"]);
    expect(groupClipSessions([])).toEqual([]);
  });

  it("names days by the arcade's calendar", () => {
    // 1 AM in UTC is still the evening before in New York.
    const played = Date.parse("2026-06-02T01:00:00Z");
    const now = Date.parse("2026-06-02T03:00:00Z");
    expect(formatSessionDay(played, "America/New_York", now)).toBe("Today");
    expect(formatSessionDay(played, "America/New_York", now + 4 * 3_600_000)).toBe("Yesterday");
    expect(formatSessionDay(played, "America/New_York", now + 72 * 3_600_000)).toContain("Jun 1");
  });
});
