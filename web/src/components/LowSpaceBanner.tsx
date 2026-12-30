import type { ReactNode } from "react";

/** Shown until the cab has room again. */
export function LowSpaceBanner({
  cabName,
  autoSavePaused,
  children,
}: {
  cabName: string;
  autoSavePaused: boolean;
  /** What to do about it. */
  children: ReactNode;
}) {
  return (
    <div
      role="alert"
      className="space-y-2 rounded-lg border-2 border-danger/60 bg-danger/15 px-4 py-4 text-sm leading-relaxed text-danger-ink sm:px-5"
    >
      <p className="text-base font-semibold text-danger-ink">{cabName} is almost out of storage</p>
      <p>
        Older live view footage is being deleted early.
        {autoSavePaused ? " New songs are not being saved as clips." : ""}
      </p>
      {children}
    </div>
  );
}
