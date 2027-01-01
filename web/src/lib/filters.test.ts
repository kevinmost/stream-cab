import { describe, expect, it } from "vitest";
import type { ClipItem } from "../types";
import {
  DEFAULT_CLIP_FILTER,
  DEFAULT_SONG_FILTER,
  type GainFilter,
  type TimelineSongFilterItem,
  clipOutcome,
  filterClips,
  filterTimelineSongs,
  hasActiveClipFilter,
  hasActiveSongFilter,
  songOutcome,
} from "./filters";

function makeClip(overrides: Partial<ClipItem>): ClipItem {
  return {
    id: "clip-1",
    cab_id: "cab-1",
    cab_name: "PIU LX 1",
    title: "Gargoyle S21 946k AA+",
    start_time: "2026-06-01T12:00:00Z",
    end_time: "2026-06-01T12:02:00Z",
    duration_sec: 120,
    size_bytes: 1_000_000,
    bytes_uploaded: 0,
    status: "ready",
    status_detail: "",
    auto_saved: true,
    created_at: "2026-06-01T12:02:00Z",
    updated_at: "2026-06-01T12:02:00Z",
    expires_at: "2026-06-08T12:02:00Z",
    ...overrides,
  };
}

function makeSong(overrides: Partial<TimelineSongFilterItem>): TimelineSongFilterItem {
  return {
    title: "Gargoyle",
    chart: "S21",
    playerLabel: "NOVA",
    laneLabel: "P1",
    plate: "ROUGH",
    outcome: "passed",
    pillLabel: "Gargoyle S21 946k AA+ RG",
    isMe: false,
    ...overrides,
  };
}

describe("clip filters", () => {
  const clips: ClipItem[] = [
    makeClip({
      id: "auto-pass-1",
      cab_id: "cab-1",
      cab_name: "PIU LX 1",
      title: "NOVA Gargoyle S21 946k AA+",
      auto_saved: true,
      status: "ready",
    }),
    makeClip({
      id: "auto-fail-title",
      cab_id: "cab-2",
      cab_name: "PIU Phoenix 2",
      title: "NOVA Conflict D22 (Failed)",
      auto_saved: true,
      status: "ready",
    }),
    makeClip({
      id: "manual-fail-status",
      cab_id: "cab-1",
      cab_name: "PIU LX 1",
      title: "Tournament Finals Set",
      auto_saved: false,
      status: "failed",
    }),
    makeClip({
      id: "manual-pass",
      cab_id: "cab-2",
      cab_name: "PIU Phoenix 2",
      title: "Warmup D14 Full Combo",
      auto_saved: undefined,
      status: "ready",
      result: "passed",
    }),
  ];

  it("reports whether any clip filter is active", () => {
    expect(hasActiveClipFilter(DEFAULT_CLIP_FILTER)).toBe(false);
    expect(hasActiveClipFilter({ ...DEFAULT_CLIP_FILTER, query: "   " })).toBe(false);
    expect(hasActiveClipFilter({ ...DEFAULT_CLIP_FILTER, query: "gargoyle" })).toBe(true);
    expect(hasActiveClipFilter({ ...DEFAULT_CLIP_FILTER, source: "auto" })).toBe(true);
    expect(hasActiveClipFilter({ ...DEFAULT_CLIP_FILTER, gain: "upscore" })).toBe(true);
    expect(hasActiveClipFilter({ ...DEFAULT_CLIP_FILTER, outcome: "failed" })).toBe(true);
    expect(hasActiveClipFilter({ ...DEFAULT_CLIP_FILTER, cabID: "cab-1" })).toBe(true);
  });

  it("goes by the saved result of the song, whatever the title says", () => {
    expect(clipOutcome({ status: "ready", title: "NOVA Conflict D24", result: "passed" })).toBe("passed");
    expect(clipOutcome({ status: "ready", title: "NOVA Conflict D24 933k AA", result: "failed" })).toBe("failed");
    // A score without a plate is not a pass.
    expect(clipOutcome({ status: "ready", title: "NOVA Conflict D24 933k AA", result: "unknown" })).toBe("");
  });

  it("goes by the title of clips without a saved result", () => {
    const outcome = (title: string) => clipOutcome({ status: "ready", title });
    // Fail screens show no score.
    expect(outcome("NOVA Conflict D24")).toBe("failed");
    expect(outcome("NOVA NEMONEMO CO-OP")).toBe("failed");
    expect(outcome("NOVA Gargoyle S21 946k AA+ RG")).toBe("passed");
    expect(outcome("NOVA Gargoyle S21 971k S")).toBe("passed");
    expect(outcome("NOVA Gargoyle S21 PG")).toBe("passed");
    expect(outcome("Song D20 (Failed)")).toBe("failed");
    expect(outcome("failed attempt")).toBe("failed");
    expect(outcome("Unfailed song")).toBe("");
    expect(outcome("Saturday set")).toBe("");
    expect(clipOutcome({ status: "failed", title: "Clean run" })).toBe("failed");
  });

  it("returns all clips when filter is default without aliasing input", () => {
    const result = filterClips(clips, DEFAULT_CLIP_FILTER);
    expect(result.map((c) => c.id)).toEqual(clips.map((c) => c.id));
    expect(result).not.toBe(clips);
  });

  it("matches multi-token case-insensitive queries across title and cab_name", () => {
    const result = filterClips(clips, { ...DEFAULT_CLIP_FILTER, query: "  phoenix   d14  " });
    expect(result.map((c) => c.id)).toEqual(["manual-pass"]);

    const lxGargoyle = filterClips(clips, { ...DEFAULT_CLIP_FILTER, query: "LX gargoyle" });
    expect(lxGargoyle.map((c) => c.id)).toEqual(["auto-pass-1"]);

    const noMatch = filterClips(clips, { ...DEFAULT_CLIP_FILTER, query: "gargoyle phoenix" });
    expect(noMatch).toEqual([]);
  });

  it("filters by source (auto vs manual)", () => {
    expect(filterClips(clips, { ...DEFAULT_CLIP_FILTER, source: "auto" }).map((c) => c.id)).toEqual([
      "auto-pass-1",
      "auto-fail-title",
    ]);
    expect(filterClips(clips, { ...DEFAULT_CLIP_FILTER, source: "manual" }).map((c) => c.id)).toEqual([
      "manual-fail-status",
      "manual-pass",
    ]);
  });

  it("filters by upscore and Pumbility gain", () => {
    const withGains = [
      ...clips,
      makeClip({ id: "upscore", upscore: true }),
      makeClip({ id: "pumbility", pumbility_up: true }),
      makeClip({ id: "both", upscore: true, pumbility_up: true }),
    ];
    const ids = (gain: GainFilter) =>
      filterClips(withGains, { ...DEFAULT_CLIP_FILTER, gain }).map((c) => c.id);
    expect(ids("upscore")).toEqual(["upscore", "both"]);
    expect(ids("pumbility")).toEqual(["pumbility", "both"]);
    expect(ids("all")).toHaveLength(withGains.length);
  });

  it("filters by outcome, leaving out clips without one", () => {
    const withUnknown = [...clips, makeClip({ id: "unknown", title: "Saturday set" })];
    expect(filterClips(withUnknown, { ...DEFAULT_CLIP_FILTER, outcome: "failed" }).map((c) => c.id)).toEqual([
      "auto-fail-title",
      "manual-fail-status",
    ]);
    expect(filterClips(withUnknown, { ...DEFAULT_CLIP_FILTER, outcome: "passed" }).map((c) => c.id)).toEqual([
      "auto-pass-1",
      "manual-pass",
    ]);
  });

  it("filters by exact cabID and combined predicates", () => {
    expect(filterClips(clips, { ...DEFAULT_CLIP_FILTER, cabID: "cab-1" }).map((c) => c.id)).toEqual([
      "auto-pass-1",
      "manual-fail-status",
    ]);

    const combined = filterClips(clips, {
      query: "phoenix",
      source: "auto",
      gain: "all",
      outcome: "failed",
      cabID: "cab-2",
    });
    expect(combined.map((c) => c.id)).toEqual(["auto-fail-title"]);

    const emptyCombined = filterClips(clips, {
      query: "phoenix",
      source: "auto",
      gain: "all",
      outcome: "failed",
      cabID: "cab-1",
    });
    expect(emptyCombined).toEqual([]);
  });
});

describe("timeline song filters", () => {
  const songs: TimelineSongFilterItem[] = [
    makeSong({
      title: "Gargoyle",
      chart: "S21",
      playerLabel: "NOVA",
      laneLabel: "P1",
      plate: "ROUGH",
      outcome: "passed",
      pillLabel: "Gargoyle S21 946k AA+ RG",
      isMe: true,
    }),
    makeSong({
      title: "Conflict",
      chart: "D14",
      playerLabel: "ALICE",
      laneLabel: "P2",
      plate: "SUPERB",
      outcome: "passed",
      pillLabel: "Conflict D14 985k SSS SG",
      isMe: false,
    }),
    makeSong({
      title: "Vacuum",
      chart: "D23",
      playerLabel: "NOVA",
      laneLabel: "P1",
      plate: "",
      outcome: "failed",
      pillLabel: "Vacuum D23 Failed",
      isMe: true,
    }),
    makeSong({
      title: "Mystery",
      chart: "CO-OP",
      playerLabel: "BOB",
      laneLabel: "P2",
      plate: "",
      outcome: "ended_early",
      pillLabel: "Mystery CO-OP Ended early",
      isMe: false,
    }),
    makeSong({
      title: "Interlude",
      chart: "",
      playerLabel: "",
      laneLabel: "P1",
      plate: "",
      outcome: "",
      pillLabel: "Interlude",
      isMe: false,
    }),
  ];

  it("reports whether any song filter is active", () => {
    expect(hasActiveSongFilter(DEFAULT_SONG_FILTER)).toBe(false);
    expect(hasActiveSongFilter({ ...DEFAULT_SONG_FILTER, query: "  " })).toBe(false);
    expect(hasActiveSongFilter({ ...DEFAULT_SONG_FILTER, query: "S21" })).toBe(true);
    expect(hasActiveSongFilter({ ...DEFAULT_SONG_FILTER, onlyMine: true })).toBe(true);
    expect(hasActiveSongFilter({ ...DEFAULT_SONG_FILTER, chartMode: "singles" })).toBe(true);
    expect(hasActiveSongFilter({ ...DEFAULT_SONG_FILTER, outcome: "failed" })).toBe(true);
  });

  it("matches queries against title, chart, player, lane, plate, outcome, and pillLabel", () => {
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "gargoyle" }).map((s) => s.title)).toEqual([
      "Gargoyle",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "d14" }).map((s) => s.title)).toEqual([
      "Conflict",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "s21 rough" }).map((s) => s.title)).toEqual([
      "Gargoyle",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "alice p2" }).map((s) => s.title)).toEqual([
      "Conflict",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "NOVA p1" }).map((s) => s.title)).toEqual([
      "Gargoyle",
      "Vacuum",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "superb" }).map((s) => s.title)).toEqual([
      "Conflict",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "ended_early" }).map((s) => s.title)).toEqual([
      "Mystery",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, query: "985k" }).map((s) => s.title)).toEqual([
      "Conflict",
    ]);
  });

  it("filters by onlyMine", () => {
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, onlyMine: true }).map((s) => s.title)).toEqual([
      "Gargoyle",
      "Vacuum",
    ]);
  });

  it("filters by chartMode (singles vs doubles)", () => {
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, chartMode: "singles" }).map((s) => s.title)).toEqual([
      "Gargoyle",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, chartMode: "doubles" }).map((s) => s.title)).toEqual([
      "Conflict",
      "Vacuum",
    ]);
  });

  it("counts a song as passed only with a plate", () => {
    expect(songOutcome({}, { result: "passed" })).toBe("passed");
    expect(songOutcome({}, { result: "failed" })).toBe("failed");
    expect(songOutcome({}, {})).toBe("");
    expect(songOutcome({}, undefined)).toBe("");
    expect(songOutcome({ outcome: "failed" }, { result: "passed" })).toBe("failed");
    expect(songOutcome({ outcome: "ended_early" }, {})).toBe("ended_early");
  });

  it("filters by outcome (passed vs failed), excluding ended_early and unknown", () => {
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, outcome: "passed" }).map((s) => s.title)).toEqual([
      "Gargoyle",
      "Conflict",
    ]);
    expect(filterTimelineSongs(songs, { ...DEFAULT_SONG_FILTER, outcome: "failed" }).map((s) => s.title)).toEqual([
      "Vacuum",
    ]);
  });

  it("handles combined filters and empty/no-match results", () => {
    expect(filterTimelineSongs([], { ...DEFAULT_SONG_FILTER, onlyMine: true })).toEqual([]);
    expect(
      filterTimelineSongs(songs, {
        query: "d23",
        onlyMine: true,
        chartMode: "doubles",
        outcome: "failed",
      }).map((s) => s.title),
    ).toEqual(["Vacuum"]);
    expect(
      filterTimelineSongs(songs, {
        query: "gargoyle",
        onlyMine: true,
        chartMode: "doubles",
        outcome: "passed",
      }),
    ).toEqual([]);
  });
});
