import { describe, expect, it } from "vitest";
import {
  ANONYMOUS_PLAYER,
  formatShortPlayerLabel,
  getPlayerColor,
  playerBadge,
  playerColorKey,
  segmentLabelPadding,
} from "./timelinePlayerStyle";

describe("timelinePlayerStyle", () => {
  it("strips #digits from player labels and preserves multi-player separators", () => {
    expect(formatShortPlayerLabel("STARFISH#1234")).toBe("STARFISH");
    expect(formatShortPlayerLabel("WALNUT#1234 · maple")).toBe("WALNUT · maple");
    expect(formatShortPlayerLabel("Basic Mode")).toBe("Basic Mode");
    expect(formatShortPlayerLabel("  robin  ")).toBe("robin");
    expect(formatShortPlayerLabel("")).toBe("");
  });

  it("assigns deterministic, role-aware colors while keeping anonymized uniform", () => {
    expect(playerColorKey({ label: "Alice", anonymized: true })).toBe("__anon__");
    expect(playerColorKey({ label: "Bob", basicMode: true })).toBe("__basic__");
    expect(playerColorKey({ label: "Basic Mode" })).toBe("__basic__");
    expect(playerColorKey({ label: "Me", isMe: true })).toBe("__me__");
    expect(playerColorKey({ label: "  Maple  " })).toBe("maple");

    const anonA = getPlayerColor({ label: "Alice", anonymized: true });
    const anonB = getPlayerColor({ label: "Bob", anonymized: true, isMe: true });
    expect(anonA).toEqual(anonB);

    const me = getPlayerColor({ label: "robin", isMe: true });
    expect(me.bar).toContain("sky-");

    const basic = getPlayerColor({ label: "Basic Mode", basicMode: true });
    expect(basic.bar).toContain("elevated");

    const mapped1 = getPlayerColor({ label: "maple", mapped: true });
    const mapped2 = getPlayerColor({ label: "MAPLE", mapped: true });
    const unmapped = getPlayerColor({ label: "maple", mapped: false });
    expect(mapped1).toEqual(mapped2);
    expect(unmapped.bar).not.toEqual(mapped1.bar);
    // Mapped and unmapped share the same base hue dot family.
    expect(unmapped.dot.split("-")[1]).toBe(mapped1.dot.split("-")[1]);
  });

  it("does not give players without a tag a color of their own or call them unlinked", () => {
    const basic = getPlayerColor({ label: "Basic Mode" });
    expect(getPlayerColor({ label: ANONYMOUS_PLAYER, mapped: false })).toEqual(basic);
    expect(playerBadge({ label: ANONYMOUS_PLAYER, mapped: false })).toBeUndefined();
    expect(playerBadge({ label: "Basic Mode", basicMode: true })).toBeUndefined();
    expect(playerBadge({ label: "MAPLE#1234", mapped: false })).toBe("Unlinked");
    expect(playerBadge({ label: "maple", mapped: true })).toBeUndefined();
    expect(playerBadge({ label: "maple", mapped: true, isMe: true })).toBe("You");
  });

  it("keeps labels inside their segments, and leaves them out where there is no room", () => {
    expect(segmentLabelPadding("STARFISH", 200)).toBe("px-1.5");
    // Cut short.
    expect(segmentLabelPadding("STARFISH", 40)).toBe("px-1.5");
    expect(segmentLabelPadding("STARFISH", 30)).toBe("px-0.5");
    // Short enough to fit.
    expect(segmentLabelPadding("Al", 30)).toBe("px-1.5");
    expect(segmentLabelPadding("STARFISH", 20)).toBeNull();
    expect(segmentLabelPadding("", 200)).toBeNull();
  });
});
