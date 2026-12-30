import { describe, expect, it } from "vitest";
import {
  ANONYMOUS_PLAYER,
  computeLaneLabelPlacements,
  formatShortPlayerLabel,
  getPlayerColor,
  playerBadge,
  playerColorKey,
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

  it("places wide labels inside, spills cramped labels into gaps, and avoids neighbor overlap", () => {
    // Wide bar fits inside.
    const wide = computeLaneLabelPlacements(
      [{ leftPct: 10, widthPct: 20, displayLabel: "maple" }],
      1000,
    );
    expect(wide[0].mode).toBe("inside");
    expect(wide[0].peekAnchor).toBe("left");

    // Cramped bar on the left spills right into open gap.
    const spillRight = computeLaneLabelPlacements(
      [{ leftPct: 5, widthPct: 1, displayLabel: "STARFISH" }],
      1000,
    );
    expect(spillRight[0].mode).toBe("outside-right");
    expect(spillRight[0].maxWidthPx).toBeGreaterThan(20);

    // Cramped bar near right edge ("Now") spills left and anchors peek right.
    const spillLeft = computeLaneLabelPlacements(
      [{ leftPct: 96, widthPct: 1, displayLabel: "STARFISH" }],
      1000,
    );
    expect(spillLeft[0].mode).toBe("outside-left");
    expect(spillLeft[0].peekAnchor).toBe("right");

    // Two cramped neighbors sharing a gap split it without exceeding raw gap width.
    const shared = computeLaneLabelPlacements(
      [
        { leftPct: 10, widthPct: 1, displayLabel: "WALNUT" },
        { leftPct: 20, widthPct: 1, displayLabel: "STARFISH" },
      ],
      1000,
    );
    // Gap between 110px and 200px is 90px; item 1 has huge right gap (790px), so item 0 gets right side.
    expect(shared[0].mode).toBe("outside-right");
    expect(shared[1].mode).toBe("outside-right");

    // Right neighbor boxed in on its right forces shared gap split.
    const boxedRight = computeLaneLabelPlacements(
      [
        { leftPct: 10, widthPct: 1, displayLabel: "WALNUT" },
        { leftPct: 22, widthPct: 1, displayLabel: "STARFISH" },
        { leftPct: 23.2, widthPct: 20, displayLabel: "maple" },
      ],
      1000,
    );
    expect(boxedRight[0].mode).toBe("outside-right");
    expect(boxedRight[1].mode).toBe("outside-left");
    // Combined spill width fits strictly inside the 110px gap (110px..220px).
    expect(boxedRight[0].maxWidthPx + boxedRight[1].maxWidthPx).toBeLessThanOrEqual(110);

    // Cramped bars with no gaps fall back to inside-tight (>=14px) or hidden (<14px).
    const packed = computeLaneLabelPlacements(
      [
        { leftPct: 0, widthPct: 2, displayLabel: "LongName" }, // 20px
        { leftPct: 2.1, widthPct: 1, displayLabel: "Tiny" }, // 10px
        { leftPct: 3.2, widthPct: 15, displayLabel: "Blocker" },
      ],
      1000,
    );
    expect(packed[0].mode).toBe("inside-tight");
    expect(packed[1].mode).toBe("hidden");
  });
});
