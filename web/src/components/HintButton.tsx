import { useEffect, useId, useRef, useState } from "react";

export interface HintButtonProps {
  label: string;
  /** Why the button does nothing. Shown on hover and focus, and on tap for touch screens. */
  hint: string;
  className?: string;
}

/** A greyed-out button that explains itself. Not `disabled`, which would also block the hint. */
export function HintButton({ label, hint, className = "" }: HintButtonProps) {
  const [open, setOpen] = useState(false);
  const hintID = useId();
  const timerRef = useRef(0);

  useEffect(() => () => window.clearTimeout(timerRef.current), []);

  const showBriefly = () => {
    setOpen(true);
    window.clearTimeout(timerRef.current);
    timerRef.current = window.setTimeout(() => setOpen(false), 2_500);
  };

  return (
    <span
      className={`relative inline-flex ${className}`}
      onPointerEnter={(e) => {
        if (e.pointerType === "mouse") setOpen(true);
      }}
      onPointerLeave={(e) => {
        if (e.pointerType === "mouse") setOpen(false);
      }}
    >
      <button
        type="button"
        aria-disabled="true"
        aria-describedby={hintID}
        onClick={showBriefly}
        onFocus={() => setOpen(true)}
        onBlur={() => setOpen(false)}
        className="inline-flex min-h-11 w-full cursor-not-allowed items-center justify-center rounded-xl border border-border bg-elevated px-3 text-xs font-semibold text-subtle"
      >
        {label}
      </button>
      <span
        id={hintID}
        role="tooltip"
        className={`pointer-events-none absolute bottom-full left-1/2 z-30 mb-1.5 -translate-x-1/2 rounded-lg border border-border-strong bg-bg px-2.5 py-1.5 text-center text-xs font-medium whitespace-nowrap text-ink shadow-lg shadow-black/50 transition-opacity ${
          open ? "opacity-100" : "opacity-0"
        }`}
      >
        {hint}
      </span>
    </span>
  );
}
