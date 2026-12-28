import { describe, expect, it } from "vitest";
import type { CabStorage, ClipItem } from "../types";
import {
  clipRetentionText,
  clipsFullMessage,
  drives,
  fitsOnDisk,
  footageLost,
  formatGB,
  lowDiskBytes,
  storageEstimates,
} from "./storage";

const GB = 1024 ** 3;
// The same numbers as TestCabStorageFits in internal/cloudstore/cabcontrol_test.go.
const one: CabStorage = {
  same_drive: true,
  recordings_free_bytes: 20 * GB,
  recordings_total_bytes: 100 * GB,
  data_free_bytes: 20 * GB,
  data_total_bytes: 100 * GB,
  recordings_bytes: 10 * GB,
  preview_bytes: 10 * GB,
  clips_bytes: 5 * GB,
  recordings_bytes_per_hour: 2 * GB,
  preview_bytes_per_hour: 2 * GB,
  clip_bytes_per_day: 5 * GB,
  live_hours: 5,
  low_space: false,
  auto_save_paused: false,
};
const two = { ...one, same_drive: false };

describe("cab storage", () => {
  it.each([
    [one, 7, 1, true],
    [one, 8, 1, false],
    [one, 5, 3, true],
    [two, 10, 1, true],
    [two, 11, 1, false],
    [two, 10, 2, false],
  ])("fits like the server (%#)", (s, live, days, want) => {
    expect(fitsOnDisk(s, live, days)).toBe(want);
  });

  it("estimates per drive, and says when it cannot", () => {
    expect(storageEstimates(one, 6, 7)).toEqual(["Live view: 6h ≈ 24 GB.", "Clips: 7 days ≈ 35 GB."]);
    expect(storageEstimates(two, 6, 1)[0]).toBe(
      "Live view: 6h ≈ 12 GB on the recordings drive and 12 GB on the other.",
    );
    const empty = { ...one, recordings_bytes_per_hour: 0, preview_bytes_per_hour: 0, clip_bytes_per_day: 0 };
    expect(storageEstimates(empty, 6, 1).join(" ")).toBe(
      "Live view: not enough footage to estimate yet. Clips: not enough footage to estimate yet.",
    );
    expect(drives(one).map((d) => d.ours)).toEqual([25 * GB]);
    expect(drives(two).map((d) => d.ours)).toEqual([10 * GB, 15 * GB]);
  });

  it("warns below 20 GB on either drive", () => {
    expect(lowDiskBytes(undefined)).toBeNull();
    expect(lowDiskBytes(one)).toBeNull();
    expect(lowDiskBytes({ ...two, data_free_bytes: 14 * GB })).toBe(14 * GB);
  });

  it("formats sizes and times", () => {
    expect([formatGB(210.4 * GB), formatGB(4.25 * GB), formatGB(3 * GB), formatGB(-1)]).toEqual([
      "210 GB",
      "4.3 GB",
      "3 GB",
      "0 GB",
    ]);
    expect(footageLost(6 * 3600, 2)).toBe(4);
    expect(footageLost(3600, 2)).toBe(0);
    const cab = (days: number) => ({
      clip_retention_days: days,
      max_clips_per_user: 50,
      low_space: false,
      auto_save_paused: false,
    });
    expect(clipRetentionText([cab(1), cab(1)])).toBe("Clips delete after 24 hours");
    expect(clipRetentionText([cab(7)])).toBe("Clips delete after 7 days");
    expect(clipRetentionText([cab(1), cab(7)])).toBe("Clips delete after 1 to 7 days, depending on the cab");
  });

  it("only calls a cab full when nothing can be replaced", () => {
    const clip = (cab_id: string, auto_saved = false) => ({ cab_id, auto_saved, status: "ready" }) as ClipItem;
    const cab = { id: "a", max_clips_per_user: 2 };
    expect(clipsFullMessage(cab, [clip("a"), clip("b")])).toBe("");
    expect(clipsFullMessage(cab, [clip("a"), clip("a", true)])).toBe("");
    expect(clipsFullMessage(cab, [clip("a"), clip("a")])).toBe(
      "All 2 of your clips on this cab were saved by hand. Delete one to save another.",
    );
  });
});
