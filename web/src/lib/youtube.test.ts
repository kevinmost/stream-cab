import { describe, expect, it } from "vitest";
import type { JobItem } from "../types";
import { privacyChangedNote, uploadedPrivacy, videoTitleLength } from "./youtube";

const done = (fields: Partial<JobItem>) => ({ status: "done", ...fields }) as JobItem;

describe("videoTitleLength", () => {
  it("counts like the server", () => {
    expect(videoTitleLength("  Gargoyle S21 ")).toBe(12);
    expect(videoTitleLength("♪😀")).toBe(2);
  });
});

describe("upload privacy", () => {
  it("shows what YouTube set, not what the player chose", () => {
    expect(uploadedPrivacy(done({ privacy: "public", youtube_privacy: "private" }))).toBe("private");
  });

  it("shows unlisted for cabs that do not report it, because they upload everything that way", () => {
    expect(uploadedPrivacy(done({ privacy: "private" }))).toBe("unlisted");
    expect(uploadedPrivacy(done({}))).toBe("unlisted");
  });

  it("points out a finished upload that is not as the player chose", () => {
    expect(privacyChangedNote(done({ privacy: "public", youtube_privacy: "private" }))).toBe(
      "You chose Public, but this video is Private.",
    );
    expect(privacyChangedNote(done({ privacy: "private" }))).toBe("You chose Private, but this video is Unlisted.");
    expect(privacyChangedNote(done({ privacy: "public", youtube_privacy: "public" }))).toBe("");
    expect(privacyChangedNote(done({}))).toBe("");
    expect(privacyChangedNote(done({ status: "uploading", privacy: "private" }))).toBe("");
  });
});
