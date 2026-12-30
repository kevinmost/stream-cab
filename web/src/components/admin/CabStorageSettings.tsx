import { drives, type DriveUse, formatGB, storageEstimates } from "../../lib/storage";
import type { AdminCabSummary } from "../../types";
import { type CabEdits, STORAGE_FIELDS, storageForm, whyNotControllable } from "./cabSettings";
import { Field, inputClass, Notice } from "./ui";

export function CabStorageSettings({
  cab,
  edits,
  onEdit,
}: {
  cab: AdminCabSummary;
  edits: CabEdits["storage"];
  onEdit: (patch: CabEdits["storage"]) => void;
}) {
  const { text, next, invalid, tooBig, grows } = storageForm(cab, edits);
  const blocked = whyNotControllable(cab);
  const storage = cab.storage;

  return (
    <div className="space-y-4">
      {blocked ? <p className="text-xs text-subtle">{blocked}</p> : null}
      {storage ? (
        drives(storage).map((drive) => <DriveBar key={drive.label} drive={drive} />)
      ) : blocked ? null : (
        <p className="text-xs text-subtle">
          The cab has not reported its disk space yet. It does once OBS has connected.
        </p>
      )}
      <fieldset disabled={Boolean(blocked)} className="space-y-3 disabled:opacity-60">
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
          {STORAGE_FIELDS.map(({ key, label, min, max, unit }) => (
            <Field key={key} label={`${label}, ${min} to ${max} ${unit}`}>
              <input
                type="number"
                inputMode="numeric"
                min={min}
                max={max}
                step={1}
                value={text[key]}
                onChange={(e) => onEdit({ [key]: e.target.value })}
                className={inputClass}
              />
            </Field>
          ))}
        </div>
        {storage && !invalid ? (
          <p className="text-xs leading-relaxed text-muted">
            {storageEstimates(storage, next.live_retention_hours, next.clip_retention_days).join(
              " ",
            )}
          </p>
        ) : null}
        {tooBig ? (
          <Notice tone={grows ? "err" : "warn"}>
            {grows
              ? "That does not fit on this cab's disk. Choose shorter times or free up space."
              : "This is more than the disk has room for, so live view is kept for a shorter time."}
          </Notice>
        ) : null}
        <p className="text-xs leading-relaxed text-subtle">
          A new clip time only affects new clips. At the limit, a player&apos;s next clip replaces
          their oldest automatic one.
        </p>
      </fieldset>
    </div>
  );
}

function DriveBar({ drive }: { drive: DriveUse }) {
  const percent = (bytes: number) =>
    drive.total > 0 ? `${Math.min(100, Math.max(0, (bytes / drive.total) * 100))}%` : "0%";
  const other = Math.max(0, drive.total - drive.free - drive.ours);
  return (
    <div className="space-y-1.5">
      <div className="flex flex-wrap justify-between gap-x-3 text-xs">
        <span className="font-medium text-ink">{drive.label}</span>
        <span className="text-muted">
          Free now: {formatGB(drive.free)} of {formatGB(drive.total)}
        </span>
      </div>
      <div
        aria-hidden="true"
        className="flex h-2.5 gap-0.5 overflow-hidden rounded-full border border-border bg-bg"
      >
        <span className="bg-accent" style={{ width: percent(drive.ours) }} />
        <span className="bg-subtle" style={{ width: percent(other) }} />
      </div>
      <p className="flex flex-wrap gap-x-4 text-xs text-subtle">
        <span>
          <Swatch color="bg-accent" /> Stream Cab {formatGB(drive.ours)}
        </span>
        <span>
          <Swatch color="bg-subtle" /> Other files {formatGB(other)}
        </span>
      </p>
    </div>
  );
}

function Swatch({ color }: { color: string }) {
  return <span aria-hidden="true" className={`mr-1 inline-block h-2 w-2 rounded-full ${color}`} />;
}
