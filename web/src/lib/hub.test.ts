import { describe, expect, it } from "vitest";
import {
  formatDuration,
  formatExpiresIn,
  formatResultShort,
  slugify,
  songClipTitle,
  splitSongClipTitle,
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

  it("splits automatic clip titles and leaves the others alone", () => {
    const tags = ["NOVA#7410"];
    const made = (song: string, player: Parameters<typeof songClipTitle>[1]) =>
      splitSongClipTitle(songClipTitle(song, player), tags);
    const nova = { raw_tag: "NOVA#7410", chart: "S21", score: 946_500, plate: "ROUGH" };
    expect(made("Gargoyle", nova)).toEqual({ song: "Gargoyle", chart: "S21", score: "946k AA+ RG" });
    expect(made("Gargoyle", { ...nova, score: 1_000_000 })).toMatchObject({ chart: "S21", score: "PG" });
    expect(made("Gargoyle", { ...nova, chart: "CO-OP", score: 0, plate: "" })).toEqual({
      song: "Gargoyle",
      chart: "CO-OP",
      score: "",
    });
    // Every grade must be known here, or those clips would show the long title.
    for (const score of [1, 500_000, 700_000, 900_000, 975_000, 995_000]) {
      expect(made("Final Audition 2 S21", { ...nova, score, plate: "" })?.song).toBe("Final Audition 2 S21");
    }
    expect(made("", nova)).toBeNull();
    expect(made("Gargoyle", { ...nova, raw_tag: "BOB#2222" })).toBeNull();
    expect(splitSongClipTitle("NOVA tournament finals", tags)).toBeNull();
    expect(splitSongClipTitle("NOVA Gargoyle S21 946k AA+ RG", [])).toBeNull();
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
