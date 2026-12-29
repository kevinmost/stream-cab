import { describe, expect, it } from "vitest";
import { fromWallTime, toWallTime } from "./wallTime";

const NY = "America/New_York";
const iso = (value: string, zone: string) => new Date(fromWallTime(value, zone)!).toISOString();

describe("wall time", () => {
  it("reads the arcade's clock, whatever the visitor's own time zone is", () => {
    expect(iso("2026-12-29T17:00", NY)).toBe("2026-12-29T22:00:00.000Z");
    expect(iso("2026-07-01T17:00", NY)).toBe("2026-07-01T21:00:00.000Z");
    expect(iso("2026-12-29T17:00", "Asia/Kolkata")).toBe("2026-12-29T11:30:00.000Z");
    expect(iso("2026-12-29T00:15", "Pacific/Auckland")).toBe("2026-12-28T11:15:00.000Z");
  });

  it("handles the days on which the clocks change", () => {
    expect(iso("2026-03-08T01:30", NY)).toBe("2026-03-08T06:30:00.000Z");
    expect(iso("2026-03-08T03:30", NY)).toBe("2026-03-08T07:30:00.000Z");
    expect(iso("2026-11-01T00:30", NY)).toBe("2026-11-01T04:30:00.000Z");
    expect(iso("2026-11-01T03:30", NY)).toBe("2026-11-01T08:30:00.000Z");
  });

  it("round-trips", () => {
    const at = Date.parse("2026-12-29T22:05:00Z");
    expect(toWallTime(at, NY)).toBe("2026-12-29T17:05");
    expect(fromWallTime(toWallTime(at, NY), NY)).toBe(at);
    expect(toWallTime(Date.parse("2026-12-30T05:00:00Z"), NY)).toBe("2026-12-30T00:00");
  });

  it("copes with bad input", () => {
    expect(fromWallTime("", NY)).toBeNull();
    expect(fromWallTime("soon", NY)).toBeNull();
    expect(iso("2026-12-29T17:00", "Not/AZone")).toBe("2026-12-29T17:00:00.000Z");
  });
});
