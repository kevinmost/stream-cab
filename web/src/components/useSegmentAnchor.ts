import { type RefObject, useLayoutEffect, useState } from "react";

export interface SegmentAnchor {
  /** The middle of the part of the segment that is in view. */
  x: number;
  /** Its top edge. */
  y: number;
}

/**
 * Where the element with this `data-segment` is within `wrapRef`, for a card that points at it.
 * Null if it is scrolled out of `scrollRef`.
 */
export function useSegmentAnchor(
  wrapRef: RefObject<HTMLElement | null>,
  scrollRef: RefObject<HTMLElement | null>,
  segment: string | null,
): SegmentAnchor | null {
  const [anchor, setAnchor] = useState<SegmentAnchor | null>(null);

  // After every render, since zooming, new footage, and resizing all move segments.
  useLayoutEffect(() => {
    const wrap = wrapRef.current;
    const view = scrollRef.current;
    if (!segment || !wrap || !view) {
      setAnchor(null);
      return;
    }
    const update = () => {
      const el = view.querySelector(`[data-segment="${CSS.escape(segment)}"]`);
      const origin = wrap.getBoundingClientRect();
      const visible = view.getBoundingClientRect();
      const box = el?.getBoundingClientRect();
      const left = Math.max(box?.left ?? 0, visible.left);
      const right = Math.min(box?.right ?? 0, visible.right);
      const next =
        box && right > left
          ? { x: (left + right) / 2 - origin.left, y: box.top - origin.top }
          : null;
      setAnchor((prev) => (prev?.x === next?.x && prev?.y === next?.y ? prev : next));
    };
    update();
    view.addEventListener("scroll", update, { passive: true });
    return () => view.removeEventListener("scroll", update);
  });

  return anchor;
}
