export interface DemoBannerProps {
  isAdmin: boolean;
  onReset: () => void;
}

export function DemoBanner({ isAdmin, onReset }: DemoBannerProps) {
  const linkClass =
    "inline-flex min-h-11 items-center justify-center rounded-xl border border-accent/45 bg-bg/50 px-3.5 text-xs font-semibold text-indigo-100 transition hover:bg-bg/80";
  return (
    <aside
      aria-label="Demo"
      className="mb-5 flex flex-col gap-3 rounded-2xl border border-accent/40 bg-accent/10 px-4 py-3 sm:flex-row sm:items-center sm:justify-between"
    >
      <p className="text-sm leading-relaxed text-indigo-100">
        <strong className="font-semibold text-white">Demo.</strong> This is sample footage on a loop,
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
