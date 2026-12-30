import type { CabChanges } from "./cabSettings";
import { plainButton, primaryButton } from "./ui";

/** The one place that saves a cab's settings, whichever tab they are on. */
export function CabSaveBar({
  changes,
  formID,
  saving,
  onDiscard,
}: {
  changes: CabChanges;
  formID: string;
  saving: boolean;
  onDiscard: () => void;
}) {
  const { labels, problem, waiting, send } = changes;
  if (labels.length === 0) return null;
  return (
    <div className="sticky bottom-0 z-10 -mx-4 -mb-4 flex flex-wrap items-center justify-end gap-x-4 gap-y-2 rounded-b-lg border-t border-border-strong bg-surface px-4 pt-3 pb-[max(0.75rem,env(safe-area-inset-bottom))] sm:-mx-5 sm:-mb-5 sm:px-5">
      <div role="status" className="min-w-0 flex-1 basis-60 text-xs">
        <p className="text-muted">
          Not saved yet: <span className="font-medium text-ink">{labels.join(", ")}</span>
        </p>
        {problem || waiting ? (
          <p className={problem ? "text-danger-ink" : "text-warn-ink"}>{problem || waiting}</p>
        ) : null}
      </div>
      <div className="flex gap-2">
        <button type="button" disabled={saving} onClick={onDiscard} className={plainButton}>
          Discard
        </button>
        <button
          type="submit"
          form={formID}
          disabled={saving || Boolean(problem) || Object.keys(send).length === 0}
          className={primaryButton}
        >
          {saving ? "Saving…" : "Save"}
        </button>
      </div>
    </div>
  );
}
