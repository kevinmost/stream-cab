import { useCallback, useEffect, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import type { AdminCabSummary, CabLogsResponse } from "../../types";
import { plainButton } from "./ui";

const LOG_POLL_MS = 5_000;

export function CabLogViewer({
  api,
  cab,
  visible,
}: {
  api: ArcadeAPI;
  cab: AdminCabSummary;
  /** Whether its tab is showing. The log only follows along while it is. */
  visible: boolean;
}) {
  const [open, setOpen] = useState(false);
  const [level, setLevel] = useState<"all" | "warn">("all");
  const [autoTail, setAutoTail] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [data, setData] = useState<CabLogsResponse | null>(null);

  const load = useCallback(
    async (silent = false) => {
      if (!cab.online) {
        setError("Cab is offline.");
        return;
      }
      if (!silent) setLoading(true);
      try {
        const res = await api.getCabLogs(cab.id, { lines: 250, level });
        setData(res);
        setError("");
      } catch (err) {
        setError(err instanceof Error ? err.message : "Could not load daemon logs.");
      } finally {
        if (!silent) setLoading(false);
      }
    },
    [api, cab.id, cab.online, level],
  );

  useEffect(() => {
    if (!open) return;
    void load(false);
  }, [open, load]);

  useEffect(() => {
    if (!open || !visible || !autoTail || !cab.online) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") void load(true);
    }, LOG_POLL_MS);
    return () => window.clearInterval(timer);
  }, [open, visible, autoTail, cab.online, load]);

  const downloadURL = api.cabLogsDownloadURL(cab.id);

  return (
    <details
      open={open}
      onToggle={(e) => setOpen((e.currentTarget as HTMLDetailsElement).open)}
      className="space-y-3 border-t border-border/70 pt-4"
    >
      <summary className="min-h-8 cursor-pointer text-sm font-semibold text-ink">
        Daemon logs
      </summary>
      {open ? (
        <div className="mt-3 space-y-3">
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={loading || !cab.online}
              onClick={() => void load(false)}
              className={plainButton}
            >
              {loading ? "Loading…" : "Refresh"}
            </button>
            <label className="inline-flex min-h-11 cursor-pointer items-center gap-2 rounded-md border border-border bg-bg px-3 text-xs font-medium text-ink">
              <input
                type="checkbox"
                checked={autoTail}
                disabled={!cab.online}
                onChange={(e) => setAutoTail(e.target.checked)}
                className="h-4 w-4 accent-accent"
              />
              Auto-tail (5s)
            </label>
            <div className="inline-flex overflow-hidden rounded-md border border-border bg-bg text-xs">
              <button
                type="button"
                aria-pressed={level === "all"}
                onClick={() => setLevel("all")}
                className={`min-h-11 px-3 font-medium transition ${
                  level === "all" ? "bg-elevated text-ink" : "text-muted hover:text-ink"
                }`}
              >
                All
              </button>
              <button
                type="button"
                aria-pressed={level === "warn"}
                onClick={() => setLevel("warn")}
                className={`min-h-11 border-l border-border px-3 font-medium transition ${
                  level === "warn" ? "bg-elevated text-warn-ink" : "text-muted hover:text-ink"
                }`}
              >
                Warn+Error
              </button>
            </div>
            {cab.online ? (
              <a
                href={downloadURL}
                download={`${cab.id}-daemon.log`}
                className={`${plainButton} inline-flex items-center`}
              >
                Download .log
              </a>
            ) : null}
          </div>

          {error ? <p className="text-xs text-danger-ink">{error}</p> : null}

          {data ? (
            <div className="space-y-1.5">
              <pre className="max-h-72 overflow-auto rounded-md border border-border bg-bg p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap break-all text-muted">
                {data.lines.length > 0 ? data.lines.join("\n") : "No matching log lines."}
              </pre>
              <p className="text-xs text-subtle">
                Showing {data.lines.length} line{data.lines.length === 1 ? "" : "s"}
                {data.truncated ? " (tail)" : ""} · secrets redacted
              </p>
            </div>
          ) : !error && loading ? (
            <p className="text-xs text-subtle">Fetching logs from cab…</p>
          ) : null}
        </div>
      ) : null}
    </details>
  );
}
