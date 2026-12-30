import { describe, expect, it } from "vitest";
import type { AdminCabSummary, CabStorage } from "../../types";
import { type CabEdits, cabChanges, NO_EDITS, withoutSaved } from "./cabSettings";

const GB = 1024 ** 3;
const storage: CabStorage = {
  same_drive: true,
  recordings_free_bytes: 100 * GB,
  recordings_total_bytes: 500 * GB,
  recordings_bytes: 0,
  recordings_bytes_per_hour: 10 * GB,
  data_free_bytes: 100 * GB,
  data_total_bytes: 500 * GB,
  preview_bytes: 0,
  preview_bytes_per_hour: GB,
  clips_bytes: 0,
  clip_bytes_per_day: GB,
  live_hours: 6,
} as CabStorage;

const cab = {
  id: "cab-1",
  name: "Cab 1",
  game_type: "piu",
  obs_capture_source: "Game",
  online: true,
  controllable: true,
  live_retention_hours: 6,
  clip_retention_days: 1,
  max_clips_per_user: 50,
  split_minutes: 5,
  dvr_span_sec: 6 * 3600,
  storage,
} as AdminCabSummary;

const edits = (patch: Partial<CabEdits>): CabEdits => ({ ...NO_EDITS, ...patch });

describe("cabChanges", () => {
  it("has nothing to send without edits, or when an edit was put back", () => {
    for (const e of [
      NO_EDITS,
      edits({ basics: { name: "Cab 1" }, storage: { live_retention_hours: "6" }, splitMinutes: 5 }),
    ]) {
      expect(cabChanges(cab, e)).toMatchObject({ labels: [], problem: "", waiting: "", send: {} });
    }
  });

  it("sends only the fields that changed", () => {
    const changes = cabChanges(cab, edits({ basics: { name: " Left cab ", game_type: "piu" } }));
    expect(changes.labels).toEqual(["Name"]);
    expect(changes.send).toEqual({ basics: { name: "Left cab" } });
  });

  it("puts every group in one save", () => {
    const changes = cabChanges(
      cab,
      edits({
        basics: { low_bitrate_preview: true },
        storage: { clip_retention_days: "7" },
        splitMinutes: 10,
      }),
    );
    expect(changes.labels).toEqual([
      "Low-bandwidth live view",
      "Saved clips",
      "Recording file length",
    ]);
    expect(changes.send).toEqual({
      basics: { low_bitrate_preview: true },
      storage: { live_retention_hours: 6, clip_retention_days: 7, max_clips_per_user: 50 },
      splitMinutes: 10,
    });
  });

  it("says what has to be fixed first", () => {
    expect(cabChanges(cab, edits({ basics: { name: "  " } })).problem).toBe(
      "The cab needs a name.",
    );
    for (const typed of ["", "0", "25", "2.5"]) {
      expect(cabChanges(cab, edits({ storage: { live_retention_hours: typed } })).problem).toBe(
        "Live view has to be 1 to 24 hours.",
      );
    }
    expect(cabChanges(cab, edits({ storage: { live_retention_hours: "24" } })).problem).toContain(
      "do not fit",
    );
  });

  it("allows shorter times on a disk that is already too full", () => {
    const full = { ...cab, storage: { ...storage, recordings_free_bytes: 0 } };
    expect(cabChanges(full, edits({ storage: { live_retention_hours: "5" } })).problem).toBe("");
  });

  it("knows how much footage a shorter live view deletes", () => {
    const lost = (hours: string, dvr_span_sec = cab.dvr_span_sec) =>
      cabChanges({ ...cab, dvr_span_sec }, edits({ storage: { live_retention_hours: hours } }))
        .footageLostHours;
    expect(lost("2")).toBe(4);
    expect(lost("2", 3600)).toBe(0);
    expect(lost("7")).toBe(0);
  });

  it("saves the rest while the cab is offline, and says what waits", () => {
    const changes = cabChanges(
      { ...cab, online: false },
      edits({
        basics: { name: "Left cab" },
        storage: { live_retention_hours: "99" },
        splitMinutes: 3,
      }),
    );
    expect(changes.send).toEqual({ basics: { name: "Left cab" } });
    expect(changes.problem).toBe("");
    expect(changes.waiting).toContain("offline");
    expect(changes.labels).toHaveLength(3);
  });
});

describe("withoutSaved", () => {
  const sent = edits({
    basics: { name: "A" },
    storage: { max_clips_per_user: "60" },
    splitMinutes: 3,
  });

  it("drops only the groups that were saved", () => {
    expect(withoutSaved(sent, sent, ["basics", "splitMinutes"])).toEqual(
      edits({ storage: { max_clips_per_user: "60" } }),
    );
  });

  it("keeps what was typed while saving", () => {
    const now = { ...sent, basics: { name: "AB" } };
    expect(withoutSaved(now, sent, ["basics", "storage", "splitMinutes"])).toEqual(
      edits({ basics: { name: "AB" } }),
    );
  });
});
