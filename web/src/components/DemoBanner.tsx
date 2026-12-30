export interface DemoBannerProps {
  isAdmin: boolean;
  onReset: () => void;
}

export function DemoBanner({ isAdmin, onReset }: DemoBannerProps) {
  const linkClass =
    "inline-flex min-h-11 items-center justify-center rounded-md border border-border-strong bg-elevated px-3.5 text-sm font-medium text-ink transition hover:bg-border";
  return (
    <aside
      aria-label="Demo"
      className="mb-5 flex flex-col gap-3 rounded-lg border border-border bg-surface px-4 py-3 sm:flex-row sm:items-center sm:justify-between"
    >
      <p className="text-sm leading-relaxed text-muted">
        <strong className="font-semibold text-ink">Demo.</strong> This is sample footage on a loop,
        not a live cab. Try anything: only you see your changes, and they go away when you close this
        tab.
      </p>
      <div className="flex shrink-0 flex-wrap gap-2">
        <a href={isAdmin ? "/a/demo" : "/admin/demo"} className={linkClass}>
          {isAdmin ? "See the player page" : "See the admin page"}
        </a>
        <button type="button" onClick={onReset} className={linkClass}>
          Reset demo
        </button>
      </div>
    </aside>
  );
}
