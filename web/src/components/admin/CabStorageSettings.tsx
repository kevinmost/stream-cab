import { useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import {
  drives,
  type DriveUse,
  fitsOnDisk,
  footageLost,
  formatGB,
  formatHours,
  storageEstimates,
} from "../../lib/storage";
import type { AdminCabSummary, UpdateCabStorageRequest } from "../../types";
import { useConfirmDialog } from "../ConfirmDialog";
import { type Act, Field, inputClass, Notice, primaryButton } from "./ui";

/** Same limits as internal/cloudstore/cabcontrol.go. */
const FIELDS: { key: keyof UpdateCabStorageRequest; label: string; min: number; max: number }[] = [
  { key: "live_retention_hours", label: "Live view (hours)", min: 1, max: 24 },
  { key: "clip_retention_days", label: "Saved clips (days)", min: 1, max: 30 },
  { key: "max_clips_per_user", label: "Max clips per player", min: 10, max: 500 },
];

export const storageSectionID = (cabID: string) => `storage-${cabID}`;

/** Why the settings that a cab carries out itself are greyed out. */
export function whyNotControllable(cab: AdminCabSummary): string {
  if (!cab.online) return "The cab is offline. You can change this once it is back.";
  if (!cab.controllable) return "This cab has to update Stream Cab first.";
  return "";
}

export function CabStorageSettings({
  api,
  cab,
  act,
}: {
  api: ArcadeAPI;
  cab: AdminCabSummary;
  act: Act;
}) {
  // Only what was typed, so that a reload does not undo it.
  const [edits, setEdits] = useState<Partial<Record<keyof UpdateCabStorageRequest, string>>>({});
  const [saving, setSaving] = useState(false);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();

  const text = (key: keyof UpdateCabStorageRequest) => edits[key] ?? String(cab[key]);
  const next = Object.fromEntries(
    FIELDS.map(({ key }) => [key, Number(text(key))]),
  ) as unknown as UpdateCabStorageRequest;
  const valid = FIELDS.every(
    ({ key, min, max }) =>
      text(key).trim() !== "" && Number.isInteger(next[key]) && next[key] >= min && next[key] <= max,
  );
  const dirty = FIELDS.some(({ key }) => text(key) !== String(cab[key]));
  const blocked = whyNotControllable(cab);

  const storage = cab.storage;
  const grows =
    next.live_retention_hours > cab.live_retention_hours ||
    next.clip_retention_days > cab.clip_retention_days;
  const tooBig =
    valid &&
    storage !== undefined &&
    !fitsOnDisk(storage, next.live_retention_hours, next.clip_retention_days);

  const save = async () => {
    const lost = footageLost(cab.dvr_span_sec, next.live_retention_hours);
    if (
      next.live_retention_hours < cab.live_retention_hours &&
      lost >= 0.1 &&
      !(await confirm({
        title: `Keep only ${formatHours(next.live_retention_hours)} of live view on ${cab.name}?`,
        message: `This deletes about ${formatHours(lost)} of footage. Saved clips stay.`,
        confirmLabel: "Delete footage",
      }))
    ) {
      return;
    }
    setSaving(true);
    const sent = edits;
    const ok = await act(() => api.updateCabStorage(cab.id, next));
    setSaving(false);
    if (ok) setEdits((now) => (now === sent ? {} : now));
  };

  return (
    <>
      {/* Outside the form, which would otherwise also get the dialog's submit event. */}
      {confirmDialog}
      <form
        id={storageSectionID(cab.id)}
        className="scroll-mt-4 space-y-3 border-t border-border/70 pt-4"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <h4 className="text-sm font-semibold text-ink">Storage</h4>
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
            {FIELDS.map(({ key, label, min, max }) => (
              <Field key={key} label={`${label}, ${min}–${max}`}>
                <input
                  type="number"
                  inputMode="numeric"
                  required
                  min={min}
                  max={max}
                  step={1}
                  value={text(key)}
                  onChange={(e) => {
                    const value = e.target.value;
                    setEdits((prev) => ({ ...prev, [key]: value }));
                  }}
                  className={inputClass}
                />
              </Field>
            ))}
          </div>
          {storage && valid ? (
            <p className="text-xs leading-relaxed text-muted">
              {storageEstimates(storage, next.live_retention_hours, next.clip_retention_days).join(" ")}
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
          <button
            type="submit"
            disabled={!dirty || !valid || (tooBig && grows) || saving}
            className={primaryButton}
          >
            {saving ? "Saving…" : "Save storage"}
          </button>
        </fieldset>
      </form>
    </>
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
