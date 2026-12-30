import type { ReactNode } from "react";

interface BrandHeaderProps {
  title?: string;
  subtitle?: string;
  href?: string;
  action?: ReactNode;
}

export function BrandHeader({
  title = "Stream Cab",
  subtitle = "",
  href,
  action,
}: BrandHeaderProps) {
  const brandInner = (
    <div className="flex items-center gap-3.5 min-w-0">
      <img
        src="/static/favicon.svg"
        alt=""
        width={44}
        height={44}
        aria-hidden="true"
        className="h-11 w-11 shrink-0"
      />
      <div className="min-w-0">
        <h1 className="text-xl text-balance break-words leading-tight font-semibold tracking-[-0.01em] text-ink decoration-border-strong underline-offset-4 group-hover:underline">{title}</h1>
        {subtitle ? <p className="text-sm text-balance text-muted">{subtitle}</p> : null}
      </div>
    </div>
  );

  return (
    <header className="mb-5 flex items-center justify-between gap-4">
      {href ? (
        <a href={href} className="group min-w-0 rounded-md">
          {brandInner}
        </a>
      ) : (
        brandInner
      )}
      {action ? <div className="shrink-0">{action}</div> : null}
    </header>
  );
}
