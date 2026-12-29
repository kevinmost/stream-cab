import { describe, expect, it } from "vitest";
import type { PlayTimeline } from "../types";
import {
  buildPlayTimelineTicks,
  formatPlaySpanTooltip,
  isCabRecentlyActive,
  layoutPlayTimelineSpans,
} from "./playTimelineMath";

const BASE = Date.parse("2026-12-29T12:00:00Z");
const isoAt = (offsetMin: number) => new Date(BASE + offsetMin * 60_000).toISOString();

describe("playTimelineMath", () => {
  it("clamps spans, scales canvas to 1h per viewport, and enforces viewport-relative min width", () => {
    const tl: PlayTimeline = {
      window_start: isoAt(-360),
      window_end: isoAt(0),
      anonymized: false,
      spans: [
        // Partially before window: clamped to -360..-180 => 0%..50%.
        { side: 1, start_time: isoAt(-400), end_time: isoAt(-180), label: "Alice", mapped: true },
        // Very short 30-second play near the end: boosted relative to 1h viewport without overflowing 100%.
        { side: 2, start_time: isoAt(-1), end_time: isoAt(-0.5), label: "Bob" },
        // Completely outside window: dropped.
        { side: 1, start_time: isoAt(-450), end_time: isoAt(-370), label: "Old" },
      ],
    };

    const layout = layoutPlayTimelineSpans(tl);
    expect(layout.canvasWidthPct).toBeCloseTo(600, 3);
    expect(layout.lanes[1]).toHaveLength(1);
    expect(layout.lanes[1][0].leftPct).toBeCloseTo(0, 3);
    expect(layout.lanes[1][0].widthPct).toBeCloseTo(50, 3);
    expect(layout.lanes[1][0].viewportWidthPct).toBeCloseTo(300, 3);
    expect(layout.lanes[2]).toHaveLength(1);
    expect(layout.lanes[2][0].widthPct).toBeGreaterThanOrEqual(0.2);
    expect(layout.lanes[2][0].widthPct).toBeLessThan(0.5);
    expect(layout.lanes[2][0].viewportWidthPct).toBeCloseTo((0.5 / 60) * 100, 3);
    expect(layout.lanes[2][0].leftPct + layout.lanes[2][0].widthPct).toBeLessThanOrEqual(100.001);
  });

  it("builds 15-minute ticks with major hour marks and omits ticks near Now", () => {
    const ticks = buildPlayTimelineTicks(BASE - 60 * 60_000, BASE, "UTC");
    expect(ticks.map((t) => t.ms)).toEqual([
      BASE - 60 * 60_000,
      BASE - 45 * 60_000,
      BASE - 30 * 60_000,
      BASE - 15 * 60_000,
    ]);
    expect(ticks[0].major).toBe(true);
    expect(ticks[1].major).toBe(false);
    expect(ticks[0].leftPct).toBeCloseTo(0, 3);
    expect(ticks[2].leftPct).toBeCloseTo(50, 3);
  });

  it("returns empty lanes for empty spans or invalid windows", () => {
    const empty = layoutPlayTimelineSpans({
      window_start: isoAt(-120),
      window_end: isoAt(0),
      anonymized: true,
      spans: [],
    });
    expect(empty.lanes[1]).toEqual([]);
    expect(empty.lanes[2]).toEqual([]);

    const bad = layoutPlayTimelineSpans({
      window_start: isoAt(0),
      window_end: isoAt(-120),
      anonymized: true,
      spans: [{ side: 1, start_time: isoAt(-60), end_time: isoAt(-30) }],
    });
    expect(bad.lanes[1]).toEqual([]);
  });

  it("detects recently active cabs within 2 minutes of window_end", () => {
    expect(isCabRecentlyActive(undefined)).toBe(false);
    expect(
      isCabRecentlyActive({
        window_start: isoAt(-120),
        window_end: isoAt(0),
        anonymized: true,
        spans: [{ side: 1, start_time: isoAt(-30), end_time: isoAt(-5) }],
      }),
    ).toBe(false);
    expect(
      isCabRecentlyActive({
        window_start: isoAt(-120),
        window_end: isoAt(0),
        anonymized: true,
        spans: [{ side: 2, start_time: isoAt(-15), end_time: isoAt(-1) }],
      }),
    ).toBe(true);
  });

  it("formats anonymized and named tooltips clearly", () => {
    const span = { side: 1 as const, start_time: isoAt(-30), end_time: isoAt(-10), label: "Alice" };
    expect(formatPlaySpanTooltip(span, true, "UTC")).toMatch(/^P1 active · 11:30/);
    expect(formatPlaySpanTooltip(span, true, "UTC")).not.toContain("Alice");
    expect(formatPlaySpanTooltip(span, false, "UTC")).toMatch(/^Alice · 11:30/);
    expect(
      formatPlaySpanTooltip(
        { side: 2, start_time: isoAt(-30), end_time: isoAt(-10), basic_mode: true },
        false,
        "UTC",
      ),
    ).toMatch(/^Basic Mode · 11:30/);
  });
});
