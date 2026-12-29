import { describe, expect, it } from "vitest";
import type { DVRChunkItem, HLSGenerationItem } from "../types";
import { clamp, parseHLSGenerations, spriteStyle, wallClockToVideoTime } from "./dvrTimelineMath";

describe("dvrTimelineMath", () => {
  it("clamp bounds values within [min, max]", () => {
    expect(clamp(-5, 0, 10)).toBe(0);
    expect(clamp(5, 0, 10)).toBe(5);
    expect(clamp(15, 0, 10)).toBe(10);
  });

  it("wallClockToVideoTime maps wall-clock timestamps across HLS generations", () => {
    const raw: HLSGenerationItem[] = [
      { id: "g1", start_time: "2026-06-01T12:00:00Z", first_seq: 1, durations_ms: [4000, 4000] },
      { id: "g2", start_time: "2026-06-01T12:01:00Z", first_seq: 1, durations_ms: [4000, 4000] },
    ];
    const parsed = parseHLSGenerations(raw);
    expect(parsed.totalDurationSec).toBe(16);
    expect(wallClockToVideoTime(Date.parse("2026-06-01T12:00:05Z"), null, null, parsed.gens)).toBe(5);
    expect(wallClockToVideoTime(Date.parse("2026-06-01T12:01:02Z"), null, null, parsed.gens)).toBe(10);
  });

  it("spriteStyle slices matching tile positions and escapes URLs", () => {
    const chunks: DVRChunkItem[] = [
      {
        id: "c1",
        filename: "c1.mkv",
        start_time: "2026-06-01T12:00:00Z",
        end_time: "2026-06-01T12:00:20Z",
        duration_sec: 20,
        size_bytes: 1000,
        sprite_url: '/sprites/c1.jpg?a="1"',
        sprite_cols: 2,
        sprite_rows: 2,
        sprite_tile_w: 240,
        sprite_tile_h: 136,
        sprite_interval_sec: 5,
        sprite_frames: 4,
      },
    ];
    const style = spriteStyle(Date.parse("2026-06-01T12:00:15Z"), chunks);
    expect(style).toEqual({
      backgroundImage: 'url("/sprites/c1.jpg?a=\\"1\\"")',
      backgroundSize: "200% 200%",
      backgroundPosition: "100% 100%",
      backgroundRepeat: "no-repeat",
    });
    expect(spriteStyle(Date.parse("2026-06-01T12:00:00Z"), [])).toBeNull();
  });
});
