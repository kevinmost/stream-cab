import { useCallback, useEffect, useId, useRef, useState } from "react";
import { platformAPI } from "../lib/api";
import { formatBytes } from "../lib/hub";
import type {
  LogArea,
  LogLevel,
  LogSettings,
  LogUsage,
  UpdateLogSettingsRequest,
} from "../types";
import { Notice, Switch } from "./admin/ui";

const AREAS: [LogArea, string, string][] = [
  ["recording", "Recording & OBS", "OBS connection, recordings, live view, and disk space"],
  ["songs", "Song detection", "Songs found or skipped, and which side could be read"],
  ["clips", "Clips & auto-save", "Why a song was saved or not, and how each clip was cut"],
  ["uploads", "YouTube uploads", "Uploads that started, finished, or failed"],
  ["connection", "Connection & updates", "Cabs going on- or offline, restarts, and version updates"],
  ["website", "Website errors", "Requests that failed on the server"],
];

const LEVELS: [LogLevel, string][] = [
  ["off", "Off"],
  ["errors", "Errors only"],
  ["all", "Everything"],
];

/** 2026-12-16 as a date for people. Log days are in UTC. */
function formatDay(day: string): string {
  const at = Date.parse(`${day}T00:00:00Z`);
  if (Number.isNaN(at)) return day;
  return new Intl.DateTimeFormat([], { dateStyle: "medium", timeZone: "UTC" }).format(at);
}

function usageName(u: LogUsage): string {
  if (!u.arcade) return "Stream Cab itself";
  const arcade = u.arcade_name || u.arcade;
  return u.cab ? `${arcade} · ${u.cab_name || u.cab}` : `${arcade} · whole arcade`;
}

/** What Stream Cab writes to its diagnostic log, and how much space that takes. */
export function LoggingSettings() {
  const headingId = useId();
  const [settings, setSettings] = useState<LogSettings | null>(null);
  const [error, setError] = useState("");
  const latest = useRef(0);
  const queue = useRef<Promise<unknown>>(Promise.resolve());

  // Requests go out one by one, so that quick changes are saved in order. Only the newest answer is shown.
  const load = useCallback(async (request: () => Promise<LogSettings>) => {
    const id = ++latest.current;
    const answer = queue.current.then(request);
    queue.current = answer.catch(() => {});
    try {
      const next = await answer;
      if (id !== latest.current) return;
      setSettings(next);
      setError("");
    } catch (err) {
      if (id !== latest.current) return;
      setError(err instanceof Error ? err.message : "Could not load the log settings.");
      const saved = await platformAPI.getLogSettings().catch(() => null);
      if (saved && id === latest.current) setSettings(saved);
    }
  }, []);

  useEffect(() => {
    void load(() => platformAPI.getLogSettings());
    return () => {
      latest.current++;
    };
  }, [load]);

  const save = (change: UpdateLogSettingsRequest) => {
    setSettings((prev) =>
      prev?.available
        ? {
            ...prev,
            enabled: change.enabled ?? prev.enabled,
            areas: { ...prev.areas, ...change.areas },
          }
        : prev,
    );
    return load(() => platformAPI.updateLogSettings(change));
  };

  return (
    <section
      aria-labelledby={headingId}
      className="space-y-6 rounded-2xl border border-border bg-surface p-5 shadow-lg shadow-black/20 sm:p-6"
    >
      <div>
        <h2 id={headingId} className="text-lg font-semibold text-ink">
          Logging
        </h2>
        <p className="mt-0.5 text-xs leading-relaxed text-muted">
          Diagnostic logs from this server, and from cabs whose arcade admin turned on sending them.
          They never contain player names, game tags, scores, video, or audio.
        </p>
      </div>

      {error ? <Notice tone="err">{error}</Notice> : null}
      {!settings ? (
        error ? null : (
          <p className="text-xs text-subtle">Loading…</p>
        )
      ) : !settings.available ? (
        <p className="text-xs text-subtle">This server does not keep a diagnostic log.</p>
      ) : (
        <>
          <div className="border-t border-border pt-5">
            <Switch
              label="Keep diagnostic logs"
              checked={settings.enabled}
              onChange={(enabled) => save({ enabled })}
            />
            <p className="text-xs leading-relaxed text-subtle">
              {settings.enabled
                ? "Turning this off stops all logging here right away. Cabs stop sending within a minute."
                : "Nothing is logged, and nothing is accepted from cabs. Logs from before are still deleted on time."}
            </p>
          </div>

          <div
            className={`space-y-4 border-t border-border pt-5 ${settings.enabled ? "" : "opacity-60"}`}
          >
            <h3 className="text-sm font-semibold text-ink">What to log</h3>
            {AREAS.map(([area, label, hint]) => (
              <LevelChoice
                key={area}
                label={label}
                hint={hint}
                level={settings.areas[area]}
                disabled={!settings.enabled}
                onChange={(level) => void save({ areas: { [area]: level } })}
              />
            ))}
          </div>

          <div className="space-y-3 border-t border-border pt-5">
            <h3 className="text-sm font-semibold text-ink">Space used</h3>
            <p className="text-xs leading-relaxed text-subtle">
              {formatBytes(settings.total_bytes)} of {formatBytes(settings.max_bytes)}
              {settings.oldest ? `, going back to ${formatDay(settings.oldest)}` : ""}. Logs are
              deleted after {settings.retention_days} days. If space runs out, the cab that uses the
              most loses its oldest day first.
            </p>
            {settings.usage.length > 0 ? (
              <ul className="divide-y divide-border rounded-xl border border-border bg-bg/50">
                {settings.usage.map((u) => (
                  <li
                    key={`${u.arcade}/${u.cab}`}
                    className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 px-3 py-2.5"
                  >
                    <div className="min-w-0">
                      <p className="text-xs font-medium break-words text-ink">{usageName(u)}</p>
                      <p className="text-xs text-subtle">
                        Since {formatDay(u.oldest)}
                        {u.cab ? (u.upload ? " · cab sends logs" : " · server logs only") : ""}
                      </p>
                    </div>
                    <span className="shrink-0 font-mono text-xs text-muted">
                      {formatBytes(u.bytes)}
                    </span>
                  </li>
                ))}
              </ul>
            ) : null}
          </div>
        </>
      )}
    </section>
  );
}

function LevelChoice({
  label,
  hint,
  level,
  disabled,
  onChange,
}: {
  label: string;
  hint: string;
  level: LogLevel;
  disabled: boolean;
  onChange: (level: LogLevel) => void;
}) {
  const name = useId();
  const hintId = useId();
  return (
    <fieldset disabled={disabled} aria-describedby={hintId}>
      <legend className="text-xs font-medium text-ink">{label}</legend>
      <p id={hintId} className="text-xs leading-relaxed text-subtle">
        {hint}
      </p>
      <div className="mt-1.5 flex flex-wrap gap-2">
        {LEVELS.map(([value, text]) => (
          <label
            key={value}
            className="inline-flex min-h-11 cursor-pointer items-center gap-2 rounded-xl border border-border bg-bg px-3 text-xs font-medium text-muted transition has-checked:border-accent has-checked:bg-accent/15 has-checked:text-ink has-disabled:cursor-not-allowed has-focus-visible:outline-2 has-focus-visible:outline-offset-2 has-focus-visible:outline-indigo-300"
          >
            <input
              type="radio"
              name={name}
              value={value}
              checked={level === value}
              onChange={() => onChange(value)}
              className="h-4 w-4 accent-accent"
            />
            {text}
          </label>
        ))}
      </div>
    </fieldset>
  );
}
