import type { CSSProperties } from "react";
import { formatClockTime } from "../lib/hub";

export interface FineTuneEdge {
  timeMs: number;
  frame: CSSProperties | null | undefined;
  canGoBack: boolean;
  canGoForward: boolean;
  onNudge: (deltaMs: number) => void;
  /** Left out while there is no video to take the time from. */
  onUseVideo?: () => void;
  onShow: () => void;
}

export interface DvrFineTuneProps {
  timezone: string;
  start: FineTuneEdge;
  end: FineTuneEdge;
  nudgeMs: number;
  presets: readonly { label: string; ms: number }[];
  onPreset: (durationMs: number) => void;
  onZoomToClip: () => void;
}

const SMALL_BUTTON =
  "min-h-8 rounded-md border border-border-strong bg-elevated px-2.5 text-xs font-medium tabular-nums text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40 pointer-coarse:min-h-11 pointer-coarse:min-w-11";

function Edge({
  name,
  edge,
  timezone,
  nudgeMs,
}: {
  name: "Start" | "End";
  edge: FineTuneEdge;
  timezone: string;
  nudgeMs: number;
}) {
  const seconds = Math.round(nudgeMs / 1000);
  return (
    <div
      role="group"
      aria-label={`Clip ${name.toLowerCase()}`}
      className="flex min-w-0 items-start gap-3"
    >
      <button
        type="button"
        onClick={edge.onShow}
        aria-label={`Show the ${name.toLowerCase()} in the video`}
        className="aspect-video w-28 shrink-0 overflow-hidden rounded-sm border border-border bg-black transition hover:border-control"
      >
        {edge.frame ? <span className="block h-full w-full" style={edge.frame} /> : null}
      </button>
      <div className="min-w-0 flex-1 space-y-2">
        <p className="flex items-baseline gap-2">
          <span className="text-xs text-muted">{name}</span>
          <span className="text-sm font-semibold tabular-nums text-ink">
            {formatClockTime(edge.timeMs, timezone, true)}
          </span>
        </p>
        <div className="flex flex-wrap gap-1.5">
          <button
            type="button"
            disabled={!edge.canGoBack}
            onClick={() => edge.onNudge(-nudgeMs)}
            className={SMALL_BUTTON}
          >
            −{seconds}s
          </button>
          <button
            type="button"
            disabled={!edge.canGoForward}
            onClick={() => edge.onNudge(nudgeMs)}
            className={SMALL_BUTTON}
          >
            +{seconds}s
          </button>
          {edge.onUseVideo ? (
            <button type="button" onClick={edge.onUseVideo} className={SMALL_BUTTON}>
              Use video position
            </button>
          ) : null}
        </div>
      </div>
    </div>
  );
}

/** The exact start and end of a clip. Hidden until someone wants more than a tapped song. */
export function DvrFineTune({
  timezone,
  start,
  end,
  nudgeMs,
  presets,
  onPreset,
  onZoomToClip,
}: DvrFineTuneProps) {
  return (
    <section
      aria-label="Adjust start and end"
      className="space-y-4 rounded-md border border-border bg-bg p-3"
    >
      <div className="grid gap-4 md:grid-cols-2">
        <Edge name="Start" edge={start} timezone={timezone} nudgeMs={nudgeMs} />
        <Edge name="End" edge={end} timezone={timezone} nudgeMs={nudgeMs} />
      </div>
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="mr-1 text-xs text-muted">Last</span>
        {presets.map((preset) => (
          <button
            key={preset.label}
            type="button"
            onClick={() => onPreset(preset.ms)}
            aria-label={`Use the last ${preset.label}`}
            className={SMALL_BUTTON}
          >
            {preset.label}
          </button>
        ))}
        <button type="button" onClick={onZoomToClip} className={`${SMALL_BUTTON} sm:ml-auto`}>
          Zoom to clip
        </button>
      </div>
    </section>
  );
}
