import { formatClockTime, formatDuration } from "../lib/hub";

export interface DvrSaveBarProps {
  timezone: string;
  startMs: number;
  endMs: number;
  title: string;
  onTitleChange: (title: string) => void;
  fineTune: boolean;
  /** Both are left out without songs, because choosing the times is the only way to pick then. */
  onToggleFineTune?: () => void;
  onCancel?: () => void;
  tooLongForYouTube: boolean;
  error: string;
  saving: boolean;
  onSave: () => void;
}

const LINK_BUTTON =
  "min-h-6 text-xs font-medium text-muted underline decoration-border-strong underline-offset-4 transition hover:text-ink pointer-coarse:min-h-11";

/** What is about to be saved, and the button that saves it. Stays on screen while something is picked. */
export function DvrSaveBar({
  timezone,
  startMs,
  endMs,
  title,
  onTitleChange,
  fineTune,
  onToggleFineTune,
  onCancel,
  tooLongForYouTube,
  error,
  saving,
  onSave,
}: DvrSaveBarProps) {
  return (
    <form
      aria-label="Save clip"
      onSubmit={(e) => {
        e.preventDefault();
        onSave();
      }}
      className="sticky bottom-0 z-30 -mx-4 -mb-4 space-y-2 rounded-b-lg border-t border-border-strong bg-surface px-4 pt-3 pb-[max(0.75rem,env(safe-area-inset-bottom))] sm:-mx-5 sm:-mb-5 sm:px-5"
    >
      <div className="flex items-center gap-2">
        <input
          type="text"
          maxLength={100}
          value={title}
          onChange={(e) => onTitleChange(e.target.value)}
          placeholder="Clip title (optional)"
          aria-label="Clip title"
          className="min-h-10 min-w-0 flex-1 rounded-md border border-control bg-bg px-3 text-base text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:text-sm pointer-coarse:min-h-11"
        />
        <button
          type="submit"
          disabled={saving || endMs <= startMs}
          className="min-h-10 shrink-0 rounded-md bg-accent px-5 text-sm font-semibold text-on-accent transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:bg-elevated disabled:text-subtle pointer-coarse:min-h-11"
        >
          {saving ? "Saving…" : "Save clip"}
        </button>
      </div>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
        <p className="mr-auto text-xs tabular-nums text-muted">
          <span className="font-semibold text-ink">
            {formatDuration((endMs - startMs) / 1000) || "0:00"}
          </span>
          {" · "}
          {formatClockTime(startMs, timezone, false)}
        </p>
        {onToggleFineTune ? (
          <button
            type="button"
            aria-expanded={fineTune}
            onClick={onToggleFineTune}
            className={LINK_BUTTON}
          >
            {fineTune ? "Hide start and end" : "Adjust start and end"}
          </button>
        ) : null}
        {onCancel ? (
          <button type="button" onClick={onCancel} className={LINK_BUTTON}>
            Cancel
          </button>
        ) : null}
      </div>
      {tooLongForYouTube ? (
        <p role="status" className="text-xs text-warn-ink">
          YouTube only takes clips over 15 minutes from verified accounts. Downloads always work.
        </p>
      ) : null}
      {error ? (
        <p role="alert" className="text-xs text-danger-ink">
          {error}
        </p>
      ) : null}
    </form>
  );
}
