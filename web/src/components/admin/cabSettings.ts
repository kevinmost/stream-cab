import { fitsOnDisk, footageLost } from "../../lib/storage";
import type { AdminCabSummary, UpdateCabStorageRequest } from "../../types";

export interface CabBasics {
  name: string;
  game_type: string;
  obs_capture_source: string;
  auto_save_disabled: boolean;
  low_bitrate_preview: boolean;
}

type StorageKey = keyof UpdateCabStorageRequest;

/** Only what was changed and not saved yet, so that a reload of the page's data does not undo it. */
export interface CabEdits {
  basics: Partial<CabBasics>;
  /** As typed, so that a field can be empty for a moment. */
  storage: Partial<Record<StorageKey, string>>;
  splitMinutes: number | null;
}

/** Each group is saved with a request of its own. */
export type SettingsGroup = keyof CabEdits;

export const NO_EDITS: CabEdits = { basics: {}, storage: {}, splitMinutes: null };

/** Same limits as internal/cloudstore/cabcontrol.go. */
export const STORAGE_FIELDS: {
  key: StorageKey;
  label: string;
  min: number;
  max: number;
  unit: string;
}[] = [
  { key: "live_retention_hours", label: "Live view", min: 1, max: 24, unit: "hours" },
  { key: "clip_retention_days", label: "Saved clips", min: 1, max: 30, unit: "days" },
  { key: "max_clips_per_user", label: "Max clips per player", min: 10, max: 500, unit: "clips" },
];

const BASICS_LABELS: Record<keyof CabBasics, string> = {
  name: "Name",
  game_type: "Game",
  obs_capture_source: "OBS source",
  auto_save_disabled: "Songs as clips",
  low_bitrate_preview: "Low-bandwidth live view",
};

/** Why the settings that a cab carries out itself are greyed out. */
export function whyNotControllable(cab: AdminCabSummary): string {
  if (!cab.online) return "The cab is offline. You can change this once it is back.";
  if (!cab.controllable) return "This cab has to update Stream Cab first.";
  return "";
}

export function savedBasics(cab: AdminCabSummary): CabBasics {
  return {
    name: cab.name,
    game_type: cab.game_type ?? "",
    obs_capture_source: cab.obs_capture_source ?? "",
    auto_save_disabled: Boolean(cab.auto_save_disabled),
    low_bitrate_preview: Boolean(cab.low_bitrate_preview),
  };
}

export interface StorageForm {
  text: Record<StorageKey, string>;
  next: UpdateCabStorageRequest;
  /** What is wrong with a number, or "". */
  invalid: string;
  tooBig: boolean;
  /** Whether it keeps more than before. Only then does the server refuse what does not fit. */
  grows: boolean;
}

export function storageForm(cab: AdminCabSummary, edits: CabEdits["storage"]): StorageForm {
  const text = {} as StorageForm["text"];
  const next = {} as UpdateCabStorageRequest;
  let invalid = "";
  for (const { key, label, min, max, unit } of STORAGE_FIELDS) {
    text[key] = edits[key] ?? String(cab[key]);
    next[key] = Number(text[key]);
    const ok =
      text[key].trim() !== "" &&
      Number.isInteger(next[key]) &&
      next[key] >= min &&
      next[key] <= max;
    if (!ok && !invalid) invalid = `${label} has to be ${min} to ${max} ${unit}.`;
  }
  return {
    text,
    next,
    invalid,
    tooBig:
      !invalid &&
      cab.storage !== undefined &&
      !fitsOnDisk(cab.storage, next.live_retention_hours, next.clip_retention_days),
    grows:
      next.live_retention_hours > cab.live_retention_hours ||
      next.clip_retention_days > cab.clip_retention_days,
  };
}

export interface CabChanges {
  /** What the save bar lists. Empty when there is nothing to save. */
  labels: string[];
  /** Has to be fixed before anything is saved, or "". */
  problem: string;
  /** Why some of it has to wait for the cab, or "". The rest can be saved. */
  waiting: string;
  /** What to send. A group that has not changed is left out, so it cannot undo someone else's change. */
  send: {
    basics?: Partial<CabBasics>;
    storage?: UpdateCabStorageRequest;
    splitMinutes?: number;
  };
  /** Hours of footage that saving would delete, or 0. */
  footageLostHours: number;
}

export function cabChanges(cab: AdminCabSummary, edits: CabEdits): CabChanges {
  const saved = savedBasics(cab);
  const basics: Partial<CabBasics> = {};
  const labels: string[] = [];
  const keep = <K extends keyof CabBasics>(key: K) => {
    const value = edits.basics[key];
    if (value === undefined || value === saved[key]) return;
    labels.push(BASICS_LABELS[key]);
    basics[key] = (typeof value === "string" ? value.trim() : value) as CabBasics[K];
  };
  (Object.keys(BASICS_LABELS) as (keyof CabBasics)[]).forEach(keep);

  const storage = storageForm(cab, edits.storage);
  const storageLabels = STORAGE_FIELDS.filter(
    ({ key }) => storage.text[key] !== String(cab[key]),
  ).map(({ label }) => label);
  labels.push(...storageLabels);

  const split =
    edits.splitMinutes !== null && edits.splitMinutes !== cab.split_minutes
      ? edits.splitMinutes
      : null;
  if (split !== null) labels.push("Recording file length");

  const send: CabChanges["send"] = {};
  let problem = "";
  if (Object.keys(basics).length > 0) {
    if (basics.name === "") problem = "The cab needs a name.";
    send.basics = basics;
  }
  const blocked = whyNotControllable(cab);
  const waiting = blocked && (storageLabels.length > 0 || split !== null) ? blocked : "";
  let footageLostHours = 0;
  if (!blocked && storageLabels.length > 0) {
    if (!problem) {
      problem =
        storage.invalid ||
        (storage.tooBig && storage.grows
          ? "These storage times do not fit on the cab's disk."
          : "");
    }
    send.storage = storage.next;
    if (storage.next.live_retention_hours < cab.live_retention_hours) {
      const lost = footageLost(cab.dvr_span_sec, storage.next.live_retention_hours);
      footageLostHours = lost >= 0.1 ? lost : 0;
    }
  }
  if (!blocked && split !== null) send.splitMinutes = split;
  return { labels, problem, waiting, send, footageLostHours };
}

/** Drops the edits that were just saved, except where something new was typed in the meantime. */
export function withoutSaved(
  now: CabEdits,
  sent: CabEdits,
  groups: readonly SettingsGroup[],
): CabEdits {
  const next = { ...now };
  if (groups.includes("basics") && now.basics === sent.basics) next.basics = NO_EDITS.basics;
  if (groups.includes("storage") && now.storage === sent.storage) next.storage = NO_EDITS.storage;
  if (groups.includes("splitMinutes") && now.splitMinutes === sent.splitMinutes) {
    next.splitMinutes = null;
  }
  return next;
}
