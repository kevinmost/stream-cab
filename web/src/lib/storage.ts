import type { CabLimits, CabStorage, ClipItem } from "../types";

const GB = 1024 ** 3;
/** Same as ReserveDiskBytes in internal/cloudstore/cabcontrol.go. */
const RESERVE_BYTES = 10 * GB;
/** Admins get an early warning below this. */
const LOW_DISK_BYTES = 20 * GB;

/** "32 GB", with one decimal only for small numbers. */
export function formatGB(bytes: number): string {
  const gb = Math.max(0, bytes) / GB;
  return `${gb < 10 ? gb.toFixed(1).replace(/\.0$/, "") : Math.round(gb)} GB`;
}

export function formatHours(hours: number): string {
  const n = Math.round(hours * 10) / 10;
  return `${n} ${n === 1 ? "hour" : "hours"}`;
}

/** "24 hours" or "7 days". */
export function formatClipRetention(days: number): string {
  return days === 1 ? "24 hours" : `${days} days`;
}

/** What players read above their clips. */
export function clipRetentionText(cabs: CabLimits[]): string {
  const days = cabs.map((c) => c.clip_retention_days);
  if (days.length === 0) return "";
  const [min, max] = [Math.min(...days), Math.max(...days)];
  return min === max
    ? `Clips delete after ${formatClipRetention(min)}`
    : `Clips delete after ${min} to ${max} days, depending on the cab`;
}

export interface DriveUse {
  label: string;
  free: number;
  total: number;
  /** What Stream Cab keeps there. */
  ours: number;
}

export function drives(s: CabStorage): DriveUse[] {
  const data = s.preview_bytes + s.clips_bytes;
  if (s.same_drive) {
    return [
      {
        label: "Disk",
        free: s.recordings_free_bytes,
        total: s.recordings_total_bytes,
        ours: s.recordings_bytes + data,
      },
    ];
  }
  return [
    {
      label: "OBS recordings drive",
      free: s.recordings_free_bytes,
      total: s.recordings_total_bytes,
      ours: s.recordings_bytes,
    },
    {
      label: "Clips and live preview drive",
      free: s.data_free_bytes,
      total: s.data_total_bytes,
      ours: data,
    },
  ];
}

/** Bytes free on the fullest drive, if that is little enough to warn admins. */
export function lowDiskBytes(s: CabStorage | undefined): number | null {
  if (!s) return null;
  const free = Math.min(...drives(s).map((d) => d.free));
  return free < LOW_DISK_BYTES ? free : null;
}

/** Same as CabStorage.Fits in internal/cloudstore/cabcontrol.go. */
export function fitsOnDisk(s: CabStorage, liveHours: number, clipDays: number): boolean {
  const recordings = s.recordings_bytes_per_hour * liveHours;
  const data = s.preview_bytes_per_hour * liveHours + s.clip_bytes_per_day * clipDays;
  const recordingsRoom = s.recordings_free_bytes + s.recordings_bytes - RESERVE_BYTES;
  const dataRoom = s.data_free_bytes + s.preview_bytes + s.clips_bytes - RESERVE_BYTES;
  return s.same_drive
    ? recordings + data <= recordingsRoom + s.preview_bytes + s.clips_bytes
    : recordings <= recordingsRoom && data <= dataRoom;
}

/** What the chosen times would take up, one sentence each. */
export function storageEstimates(s: CabStorage, liveHours: number, clipDays: number): string[] {
  const { recordings_bytes_per_hour: rec, preview_bytes_per_hour: preview } = s;
  let live = "Live view: not enough footage to estimate yet.";
  if (rec > 0) {
    live = s.same_drive
      ? `Live view: ${liveHours}h ≈ ${formatGB((rec + preview) * liveHours)}.`
      : `Live view: ${liveHours}h ≈ ${formatGB(rec * liveHours)} on the recordings drive and ${formatGB(preview * liveHours)} on the other.`;
  }
  const clips =
    s.clip_bytes_per_day > 0
      ? `Clips: ${clipDays} ${clipDays === 1 ? "day" : "days"} ≈ ${formatGB(s.clip_bytes_per_day * clipDays)}.`
      : "Clips: not enough footage to estimate yet.";
  return [live, clips];
}

/** Hours of buffered footage that a shorter live view deletes. */
export function footageLost(bufferedSec: number, liveHours: number): number {
  return Math.max(0, bufferedSec / 3600 - liveHours);
}

/** Set when a cab can save no more clips for a player, because nothing may be replaced. */
export function clipsFullMessage(
  cab: { id: string; max_clips_per_user: number },
  clips: ClipItem[],
): string {
  const mine = clips.filter((c) => c.cab_id === cab.id && c.status !== "failed");
  if (mine.length < cab.max_clips_per_user || mine.some((c) => c.auto_saved)) return "";
  return `All ${mine.length} of your clips on this cab were saved by hand. Delete one to save another.`;
}
