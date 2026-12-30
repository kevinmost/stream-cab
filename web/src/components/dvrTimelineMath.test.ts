import { describe, expect, it } from "vitest";
import type { DVRChunkItem, HLSGenerationItem } from "../types";
import {
  type DvrLaneLike,
  buildDvrSessionList,
  clamp,
  findActiveTimelineContext,
  indexWaveforms,
  needsWaveforms,
  parseHLSGenerations,
  spriteStyle,
  summarizeDvrPlayers,
  wallClockToVideoTime,
} from "./dvrTimelineMath";

describe("dvrTimelineMath", () => {
  it("asks once for the sound of each finished chunk", () => {
    const chunk = (id: string, extra: Partial<DVRChunkItem>) => ({ id, ...extra }) as DVRChunkItem;
    const chunks = [
      chunk("a", { waveform_interval_ms: 500 }),
      chunk("silent", {}),
      chunk("live", { live: true, waveform_interval_ms: 500, waveform_peaks: "AAAA" }),
    ];
    expect(needsWaveforms(chunks, new Map())).toBe(true);
    const loaded = indexWaveforms(chunks, [{ chunk_id: "a", peaks: "BBBB" }]);
    expect(loaded.get("a")).toBe("BBBB");
    expect(needsWaveforms(chunks, loaded)).toBe(false);

    // The live chunk finishes, so the timeline no longer brings its sound.
    const later = [chunks[0], chunks[1], chunk("live", { waveform_interval_ms: 500 })];
    expect(needsWaveforms(later, loaded)).toBe(true);
    // The server does not have it. Asking again would not help.
    expect(needsWaveforms(later, indexWaveforms(later, []))).toBe(false);
  });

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

  it("finds active timeline context, builds session list with song counts, and summarizes players", () => {
    const t = (min: number) => Date.parse("2026-12-29T18:00:00Z") + min * 60_000;
    const lanes: DvrLaneLike[] = [
      {
        side: 1,
        label: "P1",
        players: [
          {
            key: "p1-basic",
            startMs: t(0),
            endMs: t(10),
            label: "Basic Mode",
            shortLabel: "Basic Mode",
            isMe: false,
            anyMapped: false,
            basicMode: true,
            colorKey: "__basic__",
          },
          {
            key: "p1-me",
            startMs: t(15),
            endMs: t(30),
            label: "robin",
            shortLabel: "robin",
            isMe: true,
            anyMapped: true,
            basicMode: false,
            colorKey: "__me__",
          },
        ],
        songs: [
          {
            startMs: t(17),
            endMs: t(19),
            title: "Full Moon",
            pillLabel: "Full Moon S16 950k AAA",
            playerLabel: "robin",
            chart: "S16",
          },
          {
            startMs: t(21),
            endMs: t(23),
            title: "Gargoyle",
            pillLabel: "Gargoyle S21 940k AA+",
            playerLabel: "robin",
            chart: "S21",
          },
        ],
      },
      {
        side: 2,
        label: "P2",
        players: [
          {
            key: "p2-basic",
            startMs: t(0),
            endMs: t(10),
            label: "Basic Mode",
            shortLabel: "Basic Mode",
            isMe: false,
            anyMapped: false,
            basicMode: true,
            colorKey: "__basic__",
          },
          {
            key: "p2-maple",
            startMs: t(20),
            endMs: t(40),
            label: "maple",
            shortLabel: "maple",
            isMe: false,
            anyMapped: true,
            basicMode: false,
            colorKey: "maple",
          },
          {
            key: "p2-walnut",
            startMs: t(42),
            endMs: t(50),
            label: "WALNUT#1234",
            shortLabel: "WALNUT",
            isMe: false,
            anyMapped: false,
            basicMode: false,
            colorKey: "walnut#1234",
          },
        ],
        songs: [],
      },
    ];

    // Basic Mode on both sides collapses.
    const basicCtx = findActiveTimelineContext(t(5), lanes);
    expect(basicCtx.basicModeBoth).toBe(true);

    // Active song & both players at t(22).
    const activeCtx = findActiveTimelineContext(t(22), lanes);
    expect(activeCtx.basicModeBoth).toBe(false);
    expect(activeCtx.p1?.player?.shortLabel).toBe("robin");
    expect(activeCtx.p1?.song?.title).toBe("Gargoyle");
    expect(activeCtx.p2?.player?.shortLabel).toBe("maple");
    expect(activeCtx.p2?.song).toBeUndefined();

    // Sessions sorted newest-first with songCount per lane.
    const sessions = buildDvrSessionList(lanes);
    expect(sessions.map((s) => s.key)).toEqual([
      "p2-walnut",
      "p2-maple",
      "p1-me",
      "p1-basic",
      "p2-basic",
    ]);
    expect(sessions.find((s) => s.key === "p1-me")?.songCount).toBe(2);
    expect(sessions.find((s) => s.key === "p2-maple")?.songCount).toBe(0);

    // Players sorted: isMe first, others by latest endMs desc, Basic Mode last.
    const players = summarizeDvrPlayers(lanes);
    expect(players.map((p) => p.shortLabel)).toEqual(["robin", "WALNUT", "maple", "Basic Mode"]);
    expect(players[3].sets).toHaveLength(2);
  });
});
