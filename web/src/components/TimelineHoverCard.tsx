export interface TimelineHoverCardProps {
  anchorX: number;
  containerWidth: number;
  title: string;
  badge?: string;
  subtitle: string;
  detail?: string;
  dotClass?: string;
  onDismiss?: () => void;
}

const HALF_WIDTH_CLAMP_PX = 112;

export function TimelineHoverCard({
  anchorX,
  containerWidth,
  title,
  badge,
  subtitle,
  detail,
  dotClass,
  onDismiss,
}: TimelineHoverCardProps) {
  const maxLeft = Math.max(HALF_WIDTH_CLAMP_PX, containerWidth - HALF_WIDTH_CLAMP_PX);
  const clampedLeft =
    containerWidth > 0 ? Math.min(Math.max(anchorX, HALF_WIDTH_CLAMP_PX), maxLeft) : anchorX;

  return (
    <div
      role="status"
      aria-live="polite"
      className={`absolute bottom-full z-30 mb-1.5 max-w-[calc(100%-16px)] -translate-x-1/2 rounded-md border border-border-strong bg-elevated px-2.5 py-1.5 text-xs text-ink shadow-float ${
        onDismiss ? "pointer-events-auto" : "pointer-events-none"
      }`}
      style={{ left: `${clampedLeft}px` }}
    >
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex items-center gap-1.5">
            {dotClass ? (
              <span className={`h-2 w-2 shrink-0 rounded-xs ${dotClass}`} aria-hidden="true" />
            ) : null}
            <span className="truncate font-semibold text-ink">{title}</span>
            {badge ? (
              <span className="shrink-0 text-[11px] font-medium text-muted">
                {badge}
              </span>
            ) : null}
          </div>
          <div className="mt-0.5 whitespace-nowrap text-[11px] tabular-nums text-muted">
            {subtitle}
          </div>
          {detail ? (
            <div className="mt-0.5 max-w-[260px] truncate text-[11px] text-muted">{detail}</div>
          ) : null}
        </div>
        {onDismiss ? (
          <button
            type="button"
            aria-label="Close details"
            onClick={onDismiss}
            className="inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-sm text-xs text-muted transition hover:bg-border hover:text-ink"
          >
            ×
          </button>
        ) : null}
      </div>
    </div>
  );
}
