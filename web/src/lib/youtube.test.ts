import { describe, expect, it } from "vitest";
import type { JobItem } from "../types";
import { privacyChangedNote, uploadedPrivacy, videoSettingsProblem } from "./youtube";

describe("videoSettingsProblem", () => {
  const problem = (title: string, description = "") =>
    videoSettingsProblem({ title, description, privacy: "unlisted" });

  it("accepts what YouTube accepts", () => {
    expect(problem("Gargoyle S21")).toBe("");
    expect(problem("😀".repeat(100), "♪".repeat(1666))).toBe("");
  });

  it("refuses what YouTube refuses", () => {
    expect(problem("  ")).toMatch(/Enter a title/);
    expect(problem("😀".repeat(101))).toMatch(/100 characters/);
    expect(problem("Clip", "♪".repeat(1667))).toMatch(/too long/);
    expect(problem("a < b")).toMatch(/< or >/);
    expect(problem("Clip", "a > b")).toMatch(/< or >/);
  });
});

describe("upload privacy", () => {
  const job = (fields: Partial<JobItem>) => fields as JobItem;

  it("prefers what YouTube set, and treats old uploads as unlisted", () => {
    expect(uploadedPrivacy(job({ privacy: "public", youtube_privacy: "private" }))).toBe("private");
    expect(uploadedPrivacy(job({ privacy: "public" }))).toBe("public");
    expect(uploadedPrivacy(job({}))).toBe("unlisted");
  });

  it("points out only a privacy that YouTube changed", () => {
    expect(privacyChangedNote(job({ privacy: "public", youtube_privacy: "private" }))).toBe(
      "You chose Public, but YouTube made this video Private.",
    );
    expect(privacyChangedNote(job({ privacy: "public", youtube_privacy: "public" }))).toBe("");
    expect(privacyChangedNote(job({ privacy: "public" }))).toBe("");
  });
});
