import type Hls from "hls.js";
import type { MediaFragment } from "hls.js";
import type { CSSProperties } from "react";
import type { DVRChunkItem, HLSGenerationItem, WaveformItem } from "../types";
import { formatShortPlayerLabel, playerColorKey } from "./timelinePlayerStyle";

export interface ParsedChunk {
  chunk: DVRChunkItem;
  startMs: number;
  endMs: number;
}

export interface ParsedHLSGen {
  id: string;
  startMs: number;
  endMs: number;
  mediaStartSec: number;
  mediaEndSec: number;
}

export interface WaveformChunk {
  startMs: number;
  endMs: number;
  intervalMs: number;
  peaks: Uint8Array;
}

type SafariVideoElement = HTMLVideoElement & {
  getStartDate?: () => Date;
};

const TICK_INTERVALS_MS = [
  30_000,
  60_000,
  2 * 60_000,
  5 * 60_000,
  10 * 60_000,
  15 * 60_000,
  30 * 60_000,
  60 * 60_000,
];

export function clamp(value: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, value));
}

export function getHlsFragments(hls: Hls | null): MediaFragment[] | null {
  if (!hls || hls.levels.length === 0) return null;
  const idx =
    hls.currentLevel >= 0 && hls.currentLevel < hls.levels.length
      ? hls.currentLevel
      : hls.loadLevel >= 0 && hls.loadLevel < hls.levels.length
        ? hls.loadLevel
        : 0;
  const frags = hls.levels[idx]?.details?.fragments;
  return frags && frags.length > 0 ? frags : null;
}

export function getNativeStartDateMs(video: HTMLVideoElement): number | null {
  const getStartDate = (video as SafariVideoElement).getStartDate;
  if (typeof getStartDate !== "function") return null;
  try {
    const startDate = getStartDate.call(video);
    if (startDate instanceof Date) {
      const ms = startDate.getTime();
      if (Number.isFinite(ms) && ms > 0) return ms;
    }
  } catch {
    return null;
  }
  return null;
}

export function computeAutoZoom(spanMs: number, selectionMs: number, maxZoom: number): number {
  if (spanMs <= 0 || maxZoom <= 1) return 1;
  const effectiveSelMs = Math.max(1000, selectionMs);
  const raw = spanMs / (effectiveSelMs * 2);
  return Math.max(1, Math.min(maxZoom, Math.round(raw * 4) / 4));
}

/** Whether a finished chunk has a sound wave that is not in loaded yet. */
export function needsWaveforms(chunks: DVRChunkItem[], loaded: ReadonlyMap<string, string>): boolean {
  return chunks.some((c) => !c.live && c.waveform_interval_ms && !loaded.has(c.id));
}

/** Finished chunks that are missing from items get an empty wave, so that nobody asks for them again. */
export function indexWaveforms(chunks: DVRChunkItem[], items: WaveformItem[]): ReadonlyMap<string, string> {
  const loaded = new Map(chunks.filter((c) => !c.live).map((c) => [c.id, ""]));
  for (const w of items) loaded.set(w.chunk_id, w.peaks);
  return loaded;
}

export function decodeWaveformBase64(b64?: string): Uint8Array | null {
  if (!b64) return null;
  try {
    const bin = window.atob(b64);
    if (bin.length === 0) return null;
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) {
      out[i] = bin.charCodeAt(i);
    }
    return out;
  } catch {
    return null;
  }
}

export function pickTickIntervalMs(spanMs: number, trackWidthPx: number): number {
  if (spanMs <= 0 || trackWidthPx <= 0) return 60_000;
  const maxTicks = Math.max(2, Math.floor(trackWidthPx / 95));
  for (const candidate of TICK_INTERVALS_MS) {
    if (spanMs / candidate <= maxTicks) {
      return candidate;
    }
  }
  return TICK_INTERVALS_MS[TICK_INTERVALS_MS.length - 1];
}

export function parseChunks(chunks: DVRChunkItem[]): ParsedChunk[] {
  const out: ParsedChunk[] = [];
  for (const chunk of chunks) {
    const startMs = Date.parse(chunk.start_time);
    let endMs = Date.parse(chunk.end_time);
    if (Number.isNaN(startMs)) continue;
    if (Number.isNaN(endMs) || endMs <= startMs) {
      const durMs = chunk.duration_sec > 0 ? chunk.duration_sec * 1000 : 1000;
      endMs = startMs + durMs;
    }
    out.push({ chunk, startMs, endMs });
  }
  out.sort((a, b) => a.startMs - b.startMs);
  return out;
}

export function findChunkMatch(
  tsMs: number,
  parsed: ParsedChunk[],
): { item: ParsedChunk; inGap: boolean; clampedMs: number } | null {
  if (parsed.length === 0) return null;

  for (const item of parsed) {
    if (tsMs >= item.startMs && tsMs <= item.endMs) {
      return { item, inGap: false, clampedMs: tsMs };
    }
  }

  let best = parsed[0];
  let bestDist = Infinity;
  let bestClamped = parsed[0].startMs;

  for (const item of parsed) {
    const clamped = tsMs < item.startMs ? item.startMs : item.endMs;
    const dist = Math.abs(tsMs - clamped);
    if (dist < bestDist) {
      bestDist = dist;
      best = item;
      bestClamped = clamped;
    }
  }

  const intervalMs = (best.chunk.sprite_interval_sec > 0 ? best.chunk.sprite_interval_sec : 5) * 1000;
  return {
    item: best,
    inGap: bestDist > intervalMs * 1.5,
    clampedMs: bestClamped,
  };
}

export function spriteStyleFromParsed(tsMs: number, parsed: ParsedChunk[]): CSSProperties | null {
  const match = findChunkMatch(tsMs, parsed);
  if (!match) return null;

  const { chunk } = match.item;
  const cols = chunk.sprite_cols;
  const rows = chunk.sprite_rows;
  const frames = chunk.sprite_frames;
  if (!chunk.sprite_url || cols <= 0 || rows <= 0 || frames <= 0) {
    return null;
  }

  const intervalSec = chunk.sprite_interval_sec > 0 ? chunk.sprite_interval_sec : 5;
  const offsetSec = Math.max(0, (match.clampedMs - match.item.startMs) / 1000);
  const idx = Math.max(0, Math.min(frames - 1, Math.floor(offsetSec / intervalSec)));
  const col = idx % cols;
  const row = Math.floor(idx / cols);
  const posX = cols > 1 ? (col / (cols - 1)) * 100 : 0;
  const posY = rows > 1 ? (row / (rows - 1)) * 100 : 0;
  const safeURL = chunk.sprite_url.replace(/["\\]/g, "\\$&");

  return {
    backgroundImage: `url("${safeURL}")`,
    backgroundSize: `${cols * 100}% ${rows * 100}%`,
    backgroundPosition: `${posX}% ${posY}%`,
    backgroundRepeat: "no-repeat",
  };
}

/**
 * Returns crisp CSS background-slicing styles for a 16:9 viewport displaying
 * the 5-second sprite tile matching wall-clock timestamp `tsMs`.
 */
export function spriteStyle(tsMs: number, chunks: DVRChunkItem[]): CSSProperties | null {
  return spriteStyleFromParsed(tsMs, parseChunks(chunks));
}

export function parseHLSGenerations(gens: HLSGenerationItem[]): {
  gens: ParsedHLSGen[];
  totalDurationSec: number;
  minStartMs: number;
  maxEndMs: number;
} {
  const out: ParsedHLSGen[] = [];
  let mediaCursorSec = 0;
  let minStartMs = 0;
  let maxEndMs = 0;
  for (const g of gens) {
    if (!g.durations_ms || g.durations_ms.length === 0) continue;
    const startMs = Date.parse(g.start_time);
    if (Number.isNaN(startMs)) continue;
    let durMs = 0;
    for (const ms of g.durations_ms) {
      if (ms > 0) durMs += ms;
    }
    if (durMs <= 0) continue;
    const endMs = startMs + durMs;
    const durSec = durMs / 1000;
    out.push({
      id: g.id,
      startMs,
      endMs,
      mediaStartSec: mediaCursorSec,
      mediaEndSec: mediaCursorSec + durSec,
    });
    if (minStartMs === 0 || startMs < minStartMs) minStartMs = startMs;
    if (endMs > maxEndMs) maxEndMs = endMs;
    mediaCursorSec += durSec;
  }
  return { gens: out, totalDurationSec: mediaCursorSec, minStartMs, maxEndMs };
}

export function wallClockToMediaSec(wallMs: number, gens: ParsedHLSGen[]): number | null {
  if (gens.length === 0) return null;
  for (const g of gens) {
    if (wallMs >= g.startMs && wallMs <= g.endMs) {
      return g.mediaStartSec + (wallMs - g.startMs) / 1000;
    }
  }
  if (wallMs < gens[0].startMs) return gens[0].mediaStartSec;
  for (let i = 0; i < gens.length - 1; i += 1) {
    if (wallMs > gens[i].endMs && wallMs < gens[i + 1].startMs) {
      const distPrev = wallMs - gens[i].endMs;
      const distNext = gens[i + 1].startMs - wallMs;
      return distPrev <= distNext ? gens[i].mediaEndSec : gens[i + 1].mediaStartSec;
    }
  }
  return gens[gens.length - 1].mediaEndSec;
}

export function mediaSecToWallClock(mediaSec: number, gens: ParsedHLSGen[]): number | null {
  if (gens.length === 0 || !Number.isFinite(mediaSec)) return null;
  if (mediaSec <= 0) return gens[0].startMs;
  for (const g of gens) {
    if (mediaSec <= g.mediaEndSec + 0.05) {
      const offsetSec = clamp(mediaSec - g.mediaStartSec, 0, g.mediaEndSec - g.mediaStartSec);
      return Math.round(g.startMs + offsetSec * 1000);
    }
  }
  return gens[gens.length - 1].endMs;
}

export function videoTimeToWallClock(
  video: HTMLVideoElement,
  hls: Hls | null,
  gens: ParsedHLSGen[],
): number | null {
  const ct = video.currentTime;
  if (!Number.isFinite(ct)) return null;

  if (hls) {
    const playingDate = hls.playingDate;
    if (playingDate instanceof Date) {
      const ms = playingDate.getTime();
      if (Number.isFinite(ms) && ms > 0) return Math.round(ms);
    }

    const frags = getHlsFragments(hls);
    if (frags) {
      for (const frag of frags) {
        const pdt = frag.programDateTime;
        if (typeof pdt !== "number" || !Number.isFinite(pdt)) continue;
        if (ct >= frag.start && ct <= frag.end) {
          return Math.round(pdt + (ct - frag.start) * 1000);
        }
      }

      let bestFrag: MediaFragment | null = null;
      let bestDist = Infinity;
      let bestClampedCt = ct;
      for (const frag of frags) {
        const pdt = frag.programDateTime;
        if (typeof pdt !== "number" || !Number.isFinite(pdt)) continue;
        const clampedCt = clamp(ct, frag.start, frag.end);
        const dist = Math.abs(ct - clampedCt);
        if (dist < bestDist) {
          bestDist = dist;
          bestFrag = frag;
          bestClampedCt = clampedCt;
        }
      }
      if (bestFrag && typeof bestFrag.programDateTime === "number") {
        return Math.round(bestFrag.programDateTime + (bestClampedCt - bestFrag.start) * 1000);
      }
    }
  } else {
    const startMs = getNativeStartDateMs(video);
    if (startMs !== null) {
      return Math.round(startMs + ct * 1000);
    }
  }

  return mediaSecToWallClock(ct, gens);
}

export function getHlsLiveEdgeWallMs(hls: Hls | null, gens: ParsedHLSGen[]): number | null {
  const frags = getHlsFragments(hls);
  if (frags) {
    for (let i = frags.length - 1; i >= 0; i -= 1) {
      const frag = frags[i];
      const pdt = frag.programDateTime;
      if (typeof pdt !== "number" || !Number.isFinite(pdt)) continue;
      const durSec =
        Number.isFinite(frag.duration) && frag.duration > 0
          ? frag.duration
          : Math.max(0, frag.end - frag.start);
      return pdt + durSec * 1000;
    }
  }
  if (gens.length > 0) {
    return gens[gens.length - 1].endMs;
  }
  return null;
}

export function wallClockToVideoTime(
  wallMs: number,
  video: HTMLVideoElement | null,
  hls: Hls | null,
  gens: ParsedHLSGen[],
): number | null {
  if (!Number.isFinite(wallMs)) return null;

  if (hls) {
    const frags = getHlsFragments(hls);
    if (frags) {
      let bestFrag: MediaFragment | null = null;
      let bestDist = Infinity;
      let bestSec = 0;

      for (const frag of frags) {
        const pdt = frag.programDateTime;
        if (typeof pdt !== "number" || !Number.isFinite(pdt)) continue;
        const durSec =
          Number.isFinite(frag.duration) && frag.duration > 0
            ? frag.duration
            : Math.max(0, frag.end - frag.start);
        const fragEndMs = pdt + durSec * 1000;

        if (wallMs >= pdt && wallMs <= fragEndMs) {
          return frag.start + (wallMs - pdt) / 1000;
        }

        const clampedMs = clamp(wallMs, pdt, fragEndMs);
        const dist = Math.abs(wallMs - clampedMs);
        if (dist < bestDist) {
          bestDist = dist;
          bestFrag = frag;
          bestSec = frag.start + (clampedMs - pdt) / 1000;
        }
      }

      if (bestFrag) {
        return bestSec;
      }
    }
  } else if (video) {
    const startMs = getNativeStartDateMs(video);
    if (startMs !== null) {
      const targetSec = (wallMs - startMs) / 1000;
      const seekable = video.seekable;
      if (seekable && seekable.length > 0) {
        const minSeek = seekable.start(0);
        const maxSeek = seekable.end(seekable.length - 1);
        return clamp(targetSec, minSeek, Math.max(minSeek, maxSeek - 0.1));
      }
      return Math.max(0, targetSec);
    }
  }

  return wallClockToMediaSec(wallMs, gens);
}

export interface DvrLanePlayerLike {
  key: string;
  startMs: number;
  endMs: number;
  label: string;
  shortLabel: string;
  isMe: boolean;
  anyMapped: boolean;
  basicMode: boolean;
  colorKey: string;
}

export interface DvrLaneSongLike {
  startMs: number;
  endMs: number;
  title: string;
  pillLabel: string;
  playerLabel: string;
  chart: string;
}

export interface DvrLaneLike {
  side: 1 | 2;
  label: "P1" | "P2";
  players: DvrLanePlayerLike[];
  songs: DvrLaneSongLike[];
}

export interface ActiveSideContext {
  player?: DvrLanePlayerLike;
  song?: DvrLaneSongLike;
}

export interface ActiveTimelineContext {
  p1?: ActiveSideContext;
  p2?: ActiveSideContext;
  basicModeBoth: boolean;
}

export function findActiveTimelineContext(
  tsMs: number,
  lanes: ReadonlyArray<DvrLaneLike>,
): ActiveTimelineContext {
  if (!Number.isFinite(tsMs)) return { basicModeBoth: false };
  const findForSide = (side: 1 | 2): ActiveSideContext | undefined => {
    const lane = lanes.find((l) => l.side === side);
    if (!lane) return undefined;
    const player = lane.players.find((p) => tsMs >= p.startMs && tsMs <= p.endMs);
    const song = lane.songs.find((s) => tsMs >= s.startMs && tsMs <= s.endMs);
    if (!player && !song) return undefined;
    return { player, song };
  };
  const p1 = findForSide(1);
  const p2 = findForSide(2);
  const basicModeBoth = Boolean(
    p1?.player?.basicMode && p2?.player?.basicMode && !p1.song && !p2.song,
  );
  return { p1, p2, basicModeBoth };
}

export interface DvrSessionEntry {
  key: string;
  side: 1 | 2;
  laneLabel: "P1" | "P2";
  startMs: number;
  endMs: number;
  label: string;
  shortLabel: string;
  isMe: boolean;
  mapped: boolean;
  basicMode: boolean;
  colorKey: string;
  songCount: number;
}

export function buildDvrSessionList(lanes: ReadonlyArray<DvrLaneLike>): DvrSessionEntry[] {
  const out: DvrSessionEntry[] = [];
  for (const lane of lanes) {
    for (const p of lane.players) {
      let songCount = 0;
      for (const s of lane.songs) {
        const mid = (s.startMs + s.endMs) / 2;
        if (mid >= p.startMs - 5_000 && mid <= p.endMs + 5_000) {
          songCount += 1;
        }
      }
      out.push({
        key: p.key,
        side: lane.side,
        laneLabel: lane.label,
        startMs: p.startMs,
        endMs: p.endMs,
        label: p.label,
        shortLabel: p.shortLabel,
        isMe: p.isMe,
        mapped: p.anyMapped,
        basicMode: p.basicMode,
        colorKey: p.colorKey,
        songCount,
      });
    }
  }
  out.sort((a, b) => b.startMs - a.startMs || a.side - b.side);
  return out;
}

export interface DvrPlayerSummary {
  key: string;
  label: string;
  shortLabel: string;
  isMe: boolean;
  mapped: boolean;
  basicMode: boolean;
  sets: Array<{ key: string; side: 1 | 2; startMs: number; endMs: number }>;
}

export function summarizeDvrPlayers(lanes: ReadonlyArray<DvrLaneLike>): DvrPlayerSummary[] {
  const map = new Map<string, DvrPlayerSummary>();
  for (const lane of lanes) {
    for (const p of lane.players) {
      const key =
        p.colorKey ||
        playerColorKey({ label: p.label, isMe: p.isMe, basicMode: p.basicMode });
      const existing = map.get(key);
      if (!existing) {
        map.set(key, {
          key,
          label: p.label,
          shortLabel: p.shortLabel || formatShortPlayerLabel(p.label) || p.label,
          isMe: p.isMe,
          mapped: p.anyMapped,
          basicMode: p.basicMode,
          sets: [{ key: p.key, side: lane.side, startMs: p.startMs, endMs: p.endMs }],
        });
      } else {
        existing.mapped = existing.mapped || p.anyMapped;
        existing.sets.push({ key: p.key, side: lane.side, startMs: p.startMs, endMs: p.endMs });
      }
    }
  }

  const out = Array.from(map.values());
  for (const entry of out) {
    entry.sets.sort((a, b) => b.endMs - a.endMs || b.startMs - a.startMs);
    const latest = entry.sets[0];
    if (latest) {
      const lane = lanes.find((l) => l.side === latest.side);
      const latestPill = lane?.players.find((p) => p.key === latest.key);
      if (latestPill) {
        entry.label = latestPill.label;
        entry.shortLabel = latestPill.shortLabel || formatShortPlayerLabel(latestPill.label) || latestPill.label;
      }
    }
  }

  out.sort((a, b) => {
    if (a.isMe !== b.isMe) return a.isMe ? -1 : 1;
    if (a.basicMode !== b.basicMode) return a.basicMode ? 1 : -1;
    return (b.sets[0]?.endMs ?? 0) - (a.sets[0]?.endMs ?? 0);
  });
  return out;
}
