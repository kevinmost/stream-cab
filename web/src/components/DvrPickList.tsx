import { type Dispatch, type SetStateAction, useMemo, useState } from "react";
import {
  DEFAULT_SONG_FILTER,
  type SongFilterState,
  type SongOutcome,
  filterTimelineSongs,
  hasActiveSongFilter,
} from "../lib/filters";
import { formatClockTime, formatSpanDuration } from "../lib/hub";
import type { DvrSessionEntry } from "./dvrTimelineMath";
import { getPlayerColor } from "./timelinePlayerStyle";

export interface PickableSong {
  key: string;
  laneLabel: string;
  startMs: number;
  title: string;
  chart: string;
  /** Such as "946k AA+ RG", or "Failed". */
  result: string;
  playerLabel: string;
  plate: string;
  outcome: SongOutcome;
  pillLabel: string;
  isMe: boolean;
}

export interface DvrPickListProps<S extends PickableSong> {
  songs: S[];
  sets: DvrSessionEntry[];
  timezone: string;
  pickedKey: string;
  onPickSong: (song: S) => void;
  onPickSet: (set: DvrSessionEntry) => void;
}

const SEARCH_FROM_SONGS = 8;

const ROW =
  "flex min-h-11 w-full items-center gap-3 px-3 py-1.5 text-left text-sm transition focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent";

function rowTone(picked: boolean): string {
  return picked ? "bg-accent/15" : "hover:bg-elevated";
}

function FilterButton({
  active,
  label,
  title,
  onClick,
}: {
  active: boolean;
  label: string;
  title?: string;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      aria-pressed={active}
      aria-label={title}
      title={title}
      onClick={onClick}
      className={`min-h-8 min-w-8 rounded-sm border px-2.5 text-xs font-medium transition pointer-coarse:min-h-11 pointer-coarse:min-w-11 ${
        active
          ? "border-accent/60 bg-accent/15 text-ink"
          : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
      }`}
    >
      {label}
    </button>
  );
}

/** Everything on the timeline that can be saved with one tap: single songs, or a player's whole set. */
export function DvrPickList<S extends PickableSong>({
  songs,
  sets,
  timezone,
  pickedKey,
  onPickSong,
  onPickSet,
}: DvrPickListProps<S>) {
  const [wantedView, setWantedView] = useState<"songs" | "sets">("songs");
  const [filter, setFilter]: [SongFilterState, Dispatch<SetStateAction<SongFilterState>>] =
    useState<SongFilterState>(DEFAULT_SONG_FILTER);

  const view = songs.length === 0 ? "sets" : sets.length === 0 ? "songs" : wantedView;
  const shownSongs = useMemo(() => filterTimelineSongs(songs, filter), [songs, filter]);
  const shownSets = useMemo(
    () => (filter.onlyMine ? sets.filter((set) => set.isMe) : sets),
    [sets, filter.onlyMine],
  );

  // A filter only shows up when it would change something, or while it is on.
  const canFilter = useMemo(() => {
    const some = (test: (song: S) => boolean) => songs.some(test);
    const inView: { isMe: boolean }[] = view === "songs" ? songs : sets;
    return {
      mine: inView.some((x) => x.isMe) && inView.some((x) => !x.isMe),
      mode: some((s) => /^S\d/i.test(s.chart)) && some((s) => /^D\d/i.test(s.chart)),
      outcome: some((s) => s.outcome === "passed") && some((s) => s.outcome === "failed"),
    };
  }, [songs, sets, view]);
  const filterActive = view === "songs" ? hasActiveSongFilter(filter) : filter.onlyMine;
  const showSearch = view === "songs" && (songs.length >= SEARCH_FROM_SONGS || filter.query !== "");
  const nothingLeft = view === "songs" ? shownSongs.length === 0 : shownSets.length === 0;

  return (
    <section
      aria-label="Songs and sets on the timeline"
      className="rounded-md border border-border"
    >
      <div className="flex flex-wrap items-center gap-2 border-b border-border p-2">
        {songs.length > 0 && sets.length > 0 ? (
          <div
            role="group"
            aria-label="Pick a song or a whole set"
            className="inline-flex rounded-md border border-border bg-bg p-0.5"
          >
            {(
              [
                ["songs", `Songs (${songs.length})`],
                ["sets", `Sets (${sets.length})`],
              ] as const
            ).map(([value, label]) => (
              <button
                key={value}
                type="button"
                aria-pressed={view === value}
                onClick={() => setWantedView(value)}
                className={`min-h-7 rounded-sm px-3 text-xs font-medium tabular-nums transition pointer-coarse:min-h-10 ${
                  view === value ? "bg-elevated text-ink" : "text-muted hover:text-ink"
                }`}
              >
                {label}
              </button>
            ))}
          </div>
        ) : (
          <h4 className="px-1 text-xs font-medium tabular-nums text-muted">
            {view === "songs" ? `Songs (${songs.length})` : `Sets (${sets.length})`}
          </h4>
        )}

        {canFilter.mine || filter.onlyMine ? (
          <FilterButton
            active={filter.onlyMine}
            label="Mine"
            onClick={() => setFilter((prev) => ({ ...prev, onlyMine: !prev.onlyMine }))}
          />
        ) : null}
        {view === "songs" && (canFilter.mode || filter.chartMode !== "all")
          ? (
              [
                ["singles", "S", "Singles"],
                ["doubles", "D", "Doubles"],
              ] as const
            ).map(([mode, label, title]) => (
              <FilterButton
                key={mode}
                active={filter.chartMode === mode}
                label={label}
                title={title}
                onClick={() =>
                  setFilter((prev) => ({
                    ...prev,
                    chartMode: prev.chartMode === mode ? "all" : mode,
                  }))
                }
              />
            ))
          : null}
        {view === "songs" && (canFilter.outcome || filter.outcome !== "all")
          ? (
              [
                ["passed", "Passed"],
                ["failed", "Failed"],
              ] as const
            ).map(([outcome, label]) => (
              <FilterButton
                key={outcome}
                active={filter.outcome === outcome}
                label={label}
                onClick={() =>
                  setFilter((prev) => ({
                    ...prev,
                    outcome: prev.outcome === outcome ? "all" : outcome,
                  }))
                }
              />
            ))
          : null}

        {showSearch ? (
          <input
            type="search"
            aria-label="Search the songs on the timeline"
            placeholder="Search songs"
            value={filter.query}
            onChange={(e) => setFilter((prev) => ({ ...prev, query: e.target.value }))}
            className="min-h-8 w-full min-w-0 rounded-md border border-control bg-bg px-3 text-base text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:ml-auto sm:w-56 sm:text-sm pointer-coarse:min-h-11"
          />
        ) : null}
      </div>

      <div className="max-h-72 divide-y divide-border/60 overflow-y-auto">
        {nothingLeft && filterActive ? (
          <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-3 text-xs text-muted">
            <span>{view === "songs" ? "No songs match." : "No sets match."}</span>
            <button
              type="button"
              onClick={() => setFilter(DEFAULT_SONG_FILTER)}
              className="min-h-8 rounded-md border border-border-strong bg-elevated px-3 text-xs font-medium text-ink transition hover:bg-border pointer-coarse:min-h-11"
            >
              Clear filters
            </button>
          </div>
        ) : view === "songs" ? (
          shownSongs.map((song) => {
            const picked = song.key === pickedKey;
            const color = getPlayerColor({
              label: song.playerLabel,
              mapped: true,
              isMe: song.isMe,
              basicMode: false,
            });
            return (
              <button
                key={song.key}
                type="button"
                aria-pressed={picked}
                onClick={() => onPickSong(song)}
                className={`${ROW} ${rowTone(picked)}`}
              >
                <span className="w-6 shrink-0 text-xs text-subtle">{song.laneLabel}</span>
                <span className="flex min-w-0 flex-1 flex-col sm:flex-row sm:items-center sm:gap-3">
                  <span className="truncate font-medium text-ink sm:flex-1">
                    {song.title || song.pillLabel}
                  </span>
                  <span className="flex min-w-0 items-center gap-3 text-xs text-muted sm:contents sm:text-sm">
                    <span className="shrink-0 tabular-nums sm:w-10">{song.chart}</span>
                    <span
                      className={`shrink-0 tabular-nums sm:w-32 ${
                        song.outcome === "failed" ? "text-danger-ink" : ""
                      }`}
                    >
                      {song.result}
                    </span>
                    <span className="flex min-w-0 items-center gap-1.5 sm:w-32">
                      {song.playerLabel ? (
                        <>
                          <span
                            className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`}
                            aria-hidden="true"
                          />
                          <span className="truncate">{song.isMe ? "You" : song.playerLabel}</span>
                        </>
                      ) : null}
                    </span>
                  </span>
                </span>
                <span className="shrink-0 text-xs tabular-nums text-subtle">
                  {formatClockTime(song.startMs, timezone, false)}
                </span>
              </button>
            );
          })
        ) : (
          shownSets.map((set) => {
            const picked = set.key === pickedKey;
            const color = getPlayerColor({
              label: set.label,
              mapped: set.mapped,
              isMe: set.isMe,
              basicMode: set.basicMode,
            });
            const length = formatSpanDuration((set.endMs - set.startMs) / 1000);
            return (
              <button
                key={set.key}
                type="button"
                aria-pressed={picked}
                onClick={() => onPickSet(set)}
                className={`${ROW} ${rowTone(picked)}`}
              >
                <span className="w-6 shrink-0 text-xs text-subtle">{set.laneLabel}</span>
                <span className="flex min-w-0 flex-1 items-center gap-2">
                  <span className={`h-2 w-2 shrink-0 rounded-xs ${color.dot}`} aria-hidden="true" />
                  <span className="truncate font-medium text-ink">{set.label}</span>
                  {set.songCount > 0 ? (
                    <span className="shrink-0 text-xs text-muted">
                      {set.songCount === 1 ? "1 song" : `${set.songCount} songs`}
                    </span>
                  ) : null}
                </span>
                <span className="shrink-0 text-right text-xs tabular-nums text-subtle">
                  {formatClockTime(set.startMs, timezone, false)}
                  {length ? ` · ${length}` : ""}
                </span>
              </button>
            );
          })
        )}
      </div>
    </section>
  );
}
