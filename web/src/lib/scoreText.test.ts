import { describe, expect, it } from "vitest";
import { splitScoreText } from "./scoreText";

const toned = (text: string) =>
  splitScoreText(text)
    .filter((part) => part.tone)
    .map((part) => [part.text, part.tone]);

describe("splitScoreText", () => {
  it("colors charts by singles or doubles", () => {
    expect(toned("Gargoyle S21 / D24")).toEqual([
      ["S21", "singles"],
      ["D24", "doubles"],
    ]);
  });

  it("colors a score with its grade, but not its plate", () => {
    for (const [text, tone] of [
      ["450k F", "bronze"],
      ["946k AA+", "bronze"],
      ["950k AAA", "silver"],
      ["968k AAA+", "silver"],
      ["970k S", "gold"],
      ["985k SS+", "gold"],
      ["990k SSS", "blue"],
      ["999,500 SSS+", "blue"],
      ["PG", "blue"],
    ]) {
      expect(toned(`${text} RG`)).toEqual([[text, tone]]);
    }
  });

  it("keeps all of the text, and leaves look-alikes plain", () => {
    const text = "DUEL 2006 A Song CO-OP S2nd Failed";
    expect(splitScoreText(text)).toEqual([{ text }]);
  });
});
