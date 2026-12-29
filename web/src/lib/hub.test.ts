import { describe, expect, it } from "vitest";
import {
  formatDuration,
  formatExpiresIn,
  formatResultShort,
  slugify,
  songClipTitle,
  upsertByID,
} from "./hub";

describe("hub helpers", () => {
  it("upsertByID prepends new items and replaces existing items in place", () => {
    const initial = [
      { id: "a", v: 1 },
      { id: "b", v: 2 },
    ];
    expect(upsertByID(initial, { id: "c", v: 3 })).toEqual([
      { id: "c", v: 3 },
      { id: "a", v: 1 },
      { id: "b", v: 2 },
    ]);
    expect(upsertByID(initial, { id: "b", v: 20 })).toEqual([
      { id: "a", v: 1 },
      { id: "b", v: 20 },
    ]);
    expect(initial[1].v).toBe(2);
  });

  it("slugify normalizes and honors maxLen", () => {
    expect(slugify("  Pump It Up!!  ")).toBe("pump-it-up");
    expect(slugify("a".repeat(60), 49)).toHaveLength(49);
    expect(slugify("a".repeat(60))).toHaveLength(40);
  });

  it("formatExpiresIn formats relative expirations cleanly", () => {
    const now = Date.parse("2026-06-01T12:00:00Z");
    expect(formatExpiresIn("", now)).toBe("");
    expect(formatExpiresIn("0001-01-01T00:00:00Z", now)).toBe("");
    expect(formatExpiresIn("2026-06-01T11:59:00Z", now)).toBe("Expired");
    expect(formatExpiresIn("2026-06-01T12:35:00Z", now)).toBe("in 35m");
    expect(formatExpiresIn("2026-06-01T14:15:00Z", now)).toBe("in 2h 15m");
    expect(formatExpiresIn("2026-06-03T15:00:00Z", now)).toBe("in 2d 3h");
  });

  it("formats results, clip titles, and durations", () => {
    expect(formatResultShort(946_500, "ROUGH")).toBe("946k AA+ RG");
    expect(formatResultShort(1_000_000, "PERFECT")).toBe("PG");
    expect(
      songClipTitle("Gargoyle", { raw_tag: "NOVA#7410", chart: "S21", score: 946_500, plate: "ROUGH" }),
    ).toBe("NOVA Gargoyle S21 946k AA+ RG");
    expect(formatDuration(0)).toBe("");
    expect(formatDuration(125)).toBe("2:05");
    expect(formatDuration(3665)).toBe("1:01:05");
  });
});
