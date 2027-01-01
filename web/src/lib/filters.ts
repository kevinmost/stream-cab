import type { ClipItem, ClipResult, DVRSongItem, DVRSongPlayer } from "../types";
import { CLIP_CHART, CLIP_SCORE } from "./hub";

export type ClipSourceFilter = "all" | "auto" | "manual";
export type GainFilter = "all" | "upscore" | "pumbility";
export type OutcomeFilter = "all" | "passed" | "failed";
export type ChartModeFilter = "all" | "singles" | "doubles";
export type SongOutcome = "passed" | "failed" | "ended_early" | "";

export interface ClipFilterState {
  query: string;
  source: ClipSourceFilter;
  gain: GainFilter;
  outcome: OutcomeFilter;
  cabID: string;
}

export const DEFAULT_CLIP_FILTER: ClipFilterState = {
  query: "",
  source: "all",
  gain: "all",
  outcome: "all",
  cabID: "",
};

export interface TimelineSongFilterItem {
  title: string;
  chart: string;
  playerLabel: string;
  laneLabel: string;
  plate: string;
  outcome: SongOutcome;
  pillLabel: string;
  isMe: boolean;
}

export interface SongFilterState {
  query: string;
  onlyMine: boolean;
  chartMode: ChartModeFilter;
  outcome: OutcomeFilter;
}

export const DEFAULT_SONG_FILTER: SongFilterState = {
  query: "",
  onlyMine: false,
  chartMode: "all",
  outcome: "all",
};

const FAILED_TITLE_RE = /\bfailed\b/i;
/** The end of a title from songClipTitle without a score, and with one. */
const CHART_LAST_RE = new RegExp(`\\s(?:${CLIP_CHART})$`);
const SCORE_LAST_RE = new RegExp(`\\s(?:${CLIP_SCORE})$`);
const SINGLES_CHART_RE = /^S\d/i;
const DOUBLES_CHART_RE = /^D\d/i;

function tokenizeQuery(query: string): string[] {
  const trimmed = query.trim().toLowerCase();
  if (!trimmed) return [];
  return trimmed.split(/\s+/);
}

function matchesTokens(haystack: string, tokens: string[]): boolean {
  if (tokens.length === 0) return true;
  const lower = haystack.toLowerCase();
  return tokens.every((token) => lower.includes(token));
}

export function hasActiveClipFilter(state: ClipFilterState): boolean {
  return (
    Boolean(state.query.trim()) ||
    state.source !== "all" ||
    state.gain !== "all" ||
    state.outcome !== "all" ||
    Boolean(state.cabID)
  );
}

/** How a song ended for a player. Only a plate makes it a pass, and `result` says whether there was one. */
export function songOutcome(
  song: Pick<DVRSongItem, "outcome">,
  player: Pick<DVRSongPlayer, "result"> | undefined,
): SongOutcome {
  if (song.outcome === "failed" || player?.result === "failed") return "failed";
  return song.outcome || player?.result || "";
}

/** What to save with a clip of a song that ended this way. */
export function clipResult(outcome: SongOutcome): ClipResult {
  return outcome === "passed" || outcome === "failed" ? outcome : "unknown";
}

/** How the song in a clip ended, or "" if unknown. */
export function clipOutcome(clip: Pick<ClipItem, "status" | "title" | "result">): "passed" | "failed" | "" {
  if (clip.result) return clip.result === "unknown" ? "" : clip.result;
  // Clips from before results were saved, and clips that are not of a song, only have a title.
  const title = clip.title.trim();
  // Fail screens show no score, so the title of a failed song ends with its chart.
  if (clip.status === "failed" || FAILED_TITLE_RE.test(title) || CHART_LAST_RE.test(title)) return "failed";
  return SCORE_LAST_RE.test(title) ? "passed" : "";
}

export function filterClips<
  T extends Pick<
    ClipItem,
    "title" | "cab_id" | "cab_name" | "auto_saved" | "status" | "result" | "upscore" | "pumbility_up"
  >,
>(clips: readonly T[], state: ClipFilterState): T[] {
  if (!hasActiveClipFilter(state)) {
    return clips.slice();
  }
  const tokens = tokenizeQuery(state.query);
  return clips.filter((clip) => {
    if (state.cabID && clip.cab_id !== state.cabID) return false;
    if (state.source === "auto" && !clip.auto_saved) return false;
    if (state.source === "manual" && clip.auto_saved) return false;
    if (state.gain === "upscore" && !clip.upscore) return false;
    if (state.gain === "pumbility" && !clip.pumbility_up) return false;
    if (state.outcome !== "all" && clipOutcome(clip) !== state.outcome) return false;
    if (tokens.length > 0) {
      const haystack = `${clip.title || ""} ${clip.cab_name || ""}`;
      if (!matchesTokens(haystack, tokens)) return false;
    }
    return true;
  });
}

export function hasActiveSongFilter(state: SongFilterState): boolean {
  return (
    Boolean(state.query.trim()) ||
    state.onlyMine ||
    state.chartMode !== "all" ||
    state.outcome !== "all"
  );
}

export function filterTimelineSongs<T extends TimelineSongFilterItem>(
  items: readonly T[],
  state: SongFilterState,
): T[] {
  if (!hasActiveSongFilter(state)) {
    return items.slice();
  }
  const tokens = tokenizeQuery(state.query);
  return items.filter((item) => {
    if (state.onlyMine && !item.isMe) return false;
    if (state.chartMode === "singles" && !SINGLES_CHART_RE.test(item.chart.trim())) return false;
    if (state.chartMode === "doubles" && !DOUBLES_CHART_RE.test(item.chart.trim())) return false;
    if (state.outcome === "failed" && item.outcome !== "failed") return false;
    if (state.outcome === "passed" && item.outcome !== "passed") return false;
    if (tokens.length > 0) {
      const haystack = [
        item.title,
        item.chart,
        item.playerLabel,
        item.laneLabel,
        item.plate,
        item.outcome,
        item.pillLabel,
      ].join(" ");
      if (!matchesTokens(haystack, tokens)) return false;
    }
    return true;
  });
}
