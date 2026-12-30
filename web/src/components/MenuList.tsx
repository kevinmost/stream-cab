import { type CSSProperties, type KeyboardEvent as ReactKeyboardEvent, type ReactNode, useEffect, useRef } from "react";

export interface MenuListProps {
  label?: string;
  className?: string;
  style?: CSSProperties;
  /** returnFocus is set when focus should go back to the button that opened the menu. */
  onClose: (returnFocus: boolean) => void;
  /** Buttons or links with the role "menuitem" or "menuitemradio" and tabIndex -1. */
  children: ReactNode;
}

/** The open part of a menu. Takes focus when it appears, and moves it with the arrow keys. */
export function MenuList({ label, className, style, onClose, children }: MenuListProps) {
  const ref = useRef<HTMLDivElement | null>(null);

  const items = () => [
    ...(ref.current?.querySelectorAll<HTMLElement>('[role^="menuitem"]:not(:disabled)') ?? []),
    // Some items are hidden on wide or narrow screens.
  ].filter((item) => item.getClientRects().length > 0);

  useEffect(() => {
    const all = items();
    const first = all.find((item) => item.getAttribute("aria-checked") === "true") ?? all[0];
    (first ?? ref.current)?.focus();
  }, []);

  const onKeyDown = (e: ReactKeyboardEvent<HTMLDivElement>) => {
    if (e.key === "Tab") {
      // From the button, so that Tab goes on to whatever follows it.
      onClose(true);
      return;
    }
    const all = items();
    const at = all.indexOf(document.activeElement as HTMLElement);
    let next: number;
    if (e.key === "ArrowDown") next = at + 1;
    else if (e.key === "ArrowUp") next = at < 0 ? -1 : at - 1;
    else if (e.key === "Home") next = 0;
    else if (e.key === "End") next = -1;
    else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      onClose(true);
      return;
    } else return;
    e.preventDefault();
    e.stopPropagation();
    all.at(next === all.length ? 0 : next)?.focus();
  };

  return (
    <div
      ref={ref}
      role="menu"
      aria-label={label}
      tabIndex={-1}
      onKeyDown={onKeyDown}
      style={style}
      className={`focus:outline-none ${className ?? ""}`}
    >
      {children}
    </div>
  );
}
