import { useId, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { formatSeenAgo } from "../../lib/hub";
import type { AdminCabSummary, CommandStatus, GameProfile, TestDetectionResult } from "../../types";
import { type Chip, cabStatus, CollapsibleCard } from "../CollapsibleCard";
import { DetectionResult } from "./DetectionResult";
import {
  type Act,
  cardClass,
  CopyRow,
  dangerButton,
  Field,
  followCommand,
  inputClass,
  Notice,
  type NoticeTone,
  plainButton,
  primaryButton,
  SectionHeading,
  useIsGone,
} from "./ui";

export interface CabsSectionProps {
  api: ArcadeAPI;
  cabs: AdminCabSummary[];
  games: GameProfile[];
  daemonVersion: string;
  publicURL: string;
  githubRepo: string;
  act: Act;
}

export function CabsSection({ cabs, publicURL, githubRepo, ...rest }: CabsSectionProps) {
  const headingId = useId();
  const [adding, setAdding] = useState(false);
  const [openCabID, setOpenCabID] = useState("");
  return (
    <section aria-labelledby={headingId} className="space-y-3">
      <SectionHeading
        id={headingId}
        title="Cabs"
        hint="Status, settings, and tests for each cab"
        action={
          <button
            type="button"
            aria-expanded={adding}
            onClick={() => setAdding((prev) => !prev)}
            className={`${plainButton} shrink-0`}
          >
            {adding ? "Close" : "Add cab"}
          </button>
        }
      />
      {adding ? (
        <AddCab api={rest.api} act={rest.act} publicURL={publicURL} githubRepo={githubRepo} />
      ) : null}
      {cabs.map((cab) => (
        <CabCard
          key={cab.id}
          {...rest}
          publicURL={publicURL}
          cab={cab}
          open={openCabID === cab.id}
          onToggle={() => setOpenCabID((prev) => (prev === cab.id ? "" : cab.id))}
        />
      ))}
      {cabs.length === 0 && !adding ? (
        <p className={`${cardClass} px-4 py-6 text-center text-sm text-muted`}>
          No cabs yet. Add one to start recording.
        </p>
      ) : null}
    </section>
  );
}

function slugify(name: string): string {
  return name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 49);
}

function AddCab({
  api,
  act,
  publicURL,
  githubRepo,
}: Pick<CabsSectionProps, "api" | "act" | "publicURL" | "githubRepo">) {
  const [name, setName] = useState("");
  const [customID, setCustomID] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<{ name: string; token: string } | null>(null);
  const id = customID ?? slugify(name);

  const create = async () => {
    setCreating(true);
    await act(async () => {
      const { cab, cab_token } = await api.createCab({ id, name: name.trim() });
      setCreated({ name: cab.name, token: cab_token ?? "" });
    });
    setCreating(false);
  };

  return (
    <div className={`${cardClass} space-y-5 p-4 sm:p-5`}>
      {created ? (
        <Notice tone="ok">{created.name} is added. Now connect its PC.</Notice>
      ) : (
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            void create();
          }}
        >
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Cab name">
              <input
                type="text"
                required
                maxLength={80}
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="Pump It Up"
                className={inputClass}
              />
            </Field>
            <Field label="Cab ID (cannot be changed later)">
              <input
                type="text"
                required
                minLength={2}
                maxLength={49}
                value={id}
                onChange={(e) => setCustomID(e.target.value.toLowerCase())}
                placeholder="pump-it-up"
                className={`${inputClass} font-mono`}
              />
            </Field>
          </div>
          <button type="submit" disabled={creating} className={primaryButton}>
            {creating ? "Adding…" : "Add cab"}
          </button>
        </form>
      )}

      <ol className="list-decimal space-y-4 pl-5 text-sm text-muted marker:font-semibold marker:text-ink">
        <li className="space-y-2">
          <p>On the cab&apos;s Windows PC, run this in PowerShell:</p>
          <CopyRow
            text={`irm https://raw.githubusercontent.com/${githubRepo || "kevinmost/stream-cab"}/main/scripts/install-daemon.ps1 | iex`}
          />
        </li>
        <li className="space-y-2">
          <p>When it asks for the server URL, enter:</p>
          <CopyRow text={publicURL} />
        </li>
        <li className="space-y-2">
          <p>When it asks for the cab token, enter:</p>
          {created ? (
            <>
              <CopyRow text={created.token} />
              <p className="text-xs text-amber-200">Copy it now. It is shown only once.</p>
            </>
          ) : (
            <p className="text-xs text-subtle">The token appears here once you add the cab.</p>
          )}
        </li>
      </ol>

      <details className="text-xs leading-relaxed text-muted">
        <summary className="min-h-8 cursor-pointer font-medium text-ink">
          Setting up OBS by hand
        </summary>
        <p className="mt-1">
          The installer sets up OBS for you. To run that part again, for example after switching OBS
          profiles, use{" "}
          <code className="font-mono text-ink">stream-cab-daemon.exe configure-obs</code>. To do it
          yourself:
        </p>
        <ol className="mt-2 list-decimal space-y-1 pl-5">
          <li>In Settings → Output, set Output Mode to Advanced and open the Recording tab.</li>
          <li>
            Set Recording Format to Matroska Video (.mkv). Hybrid MP4 has a bug that breaks
            splitting.
          </li>
          <li>If you also stream, pick “(Use stream encoder)” so that OBS encodes only once.</li>
          <li>Turn on Automatic File Splitting, by time, every 5 minutes.</li>
          <li>Turn on Tools → WebSocket Server Settings.</li>
        </ol>
      </details>
    </div>
  );
}

interface CabForm {
  name: string;
  game_type: string;
  obs_capture_source: string;
  auto_save_disabled: boolean;
  low_bitrate_preview: boolean;
}

type CabCardProps = Pick<CabsSectionProps, "api" | "games" | "daemonVersion" | "publicURL" | "act"> & {
  cab: AdminCabSummary;
  open: boolean;
  onToggle: () => void;
};

type Job = "detection" | "split" | "restart";

interface JobState {
  running: boolean;
  tone: NoticeTone;
  message: string;
  detection?: TestDetectionResult;
}

const UNKNOWN_RESULT =
  "The cab did not answer in time, so the result is unknown. It may be installing an update. Check its status before you try again.";

function CabCard({
  api,
  cab,
  games,
  daemonVersion,
  publicURL,
  act,
  open,
  onToggle,
}: CabCardProps) {
  // Only what was typed, so that a reload does not undo it. Kept here so closing the card does not either.
  const [edits, setEdits] = useState<Partial<CabForm>>({});
  const [saving, setSaving] = useState(false);
  const [job, setJob] = useState<JobState | null>(null);
  const [token, setToken] = useState("");
  const isGone = useIsGone();

  const saved: CabForm = {
    name: cab.name,
    game_type: cab.game_type ?? "",
    obs_capture_source: cab.obs_capture_source ?? "",
    auto_save_disabled: Boolean(cab.auto_save_disabled),
    low_bitrate_preview: Boolean(cab.low_bitrate_preview),
  };
  const form: CabForm = { ...saved, ...edits };
  const dirty = (Object.keys(saved) as (keyof CabForm)[]).some((key) => form[key] !== saved[key]);
  const edit = (patch: Partial<CabForm>) => setEdits((prev) => ({ ...prev, ...patch }));

  const status = cabStatus(cab);
  const chips: Chip[] = [status];
  if (cab.recording_error) chips.push({ label: "Recording problem", tone: "warn" });
  if (dirty) chips.push({ label: "Unsaved changes", tone: "warn" });

  const save = async () => {
    setSaving(true);
    const sent = edits;
    const ok = await act(() =>
      api.updateCab(cab.id, {
        ...form,
        name: form.name.trim(),
        obs_capture_source: form.obs_capture_source.trim(),
      }),
    );
    setSaving(false);
    if (ok) setEdits((now) => (now === sent ? {} : now));
  };

  const runJob = async (
    kind: Job,
    start: () => Promise<{ command: CommandStatus }>,
    timeoutMs: number,
  ) => {
    setJob({ running: true, tone: "pending", message: "Asking the cab…" });
    let next: JobState;
    try {
      const { command } = await start();
      const end = await followCommand(api, command, timeoutMs, isGone, (message) =>
        setJob({ running: true, tone: "pending", message }),
      );
      if (!end) return;
      next = finishedJob(kind, end);
    } catch (err) {
      if (isGone()) return;
      const message = err instanceof Error ? err.message : "The cab could not do that.";
      next = { running: false, tone: "err", message };
    }
    setJob(next);
  };

  const restart = () => {
    if (
      window.confirm(
        `Restart Stream Cab on ${cab.name}? It goes offline for a moment while OBS keeps recording. If it does not come back, someone has to start it on the PC.`,
      )
    ) {
      void runJob("restart", () => api.restartCab(cab.id), 45_000);
    }
  };

  const rotateToken = () => {
    if (
      window.confirm(
        `Make a new token for ${cab.name}? The cab disconnects until you enter the new token on its PC.`,
      )
    ) {
      void act(async () => setToken((await api.rotateCabToken(cab.id)).cab_token ?? ""));
    }
  };

  const deleteCab = () => {
    if (window.confirm(`Permanently delete ${cab.name} and its timeline?`)) {
      void act(() => api.deleteCab(cab.id));
    }
  };

  // Why a button is greyed out. The first reason that applies is shown below the buttons.
  const offline = !cab.online
    ? "The cab is offline."
    : !cab.obs_connected
      ? "OBS is not connected on this cab."
      : "";
  const noDetection =
    offline ||
    (form.game_type !== saved.game_type || form.obs_capture_source !== saved.obs_capture_source
      ? "Save your changes to test detection."
      : !saved.game_type || !saved.obs_capture_source
        ? "Choose a game and an OBS source to test detection."
        : "");
  const noSplit =
    offline ||
    (!cab.recording_active
      ? "OBS is not recording."
      : !cab.split_supported
        ? "OBS cannot split recordings on this cab. Turn on Automatic File Splitting."
        : "");

  const updating = cab.online && daemonVersion && cab.daemon_version !== daemonVersion;
  const facts = [
    `Seen ${formatSeenAgo(cab.last_seen_at)}`,
    cab.daemon_version
      ? `Stream Cab ${cab.daemon_version}${updating ? ` (updating to ${daemonVersion})` : ""}`
      : "",
    cab.obs_version ? `OBS ${cab.obs_version}` : "",
    cab.dvr_retention_hours > 0 ? `Keeps ${cab.dvr_retention_hours}h of video` : "",
    `ID ${cab.id}`,
  ].filter(Boolean);
  const sources = cab.obs_sources ?? [];

  return (
    <CollapsibleCard title={cab.name} chips={chips} open={open} onToggle={onToggle}>
      <div className="space-y-5">
        <p className="text-xs leading-relaxed text-subtle">{facts.join(" · ")}</p>
        {cab.recording_error ? <Notice tone="warn">{cab.recording_error}</Notice> : null}

        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <Field label="Name">
            <input
              type="text"
              required
              maxLength={80}
              value={form.name}
              onChange={(e) => edit({ name: e.target.value })}
              className={inputClass}
            />
          </Field>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Game to detect">
              <select
                value={form.game_type}
                onChange={(e) => edit({ game_type: e.target.value })}
                className={inputClass}
              >
                <option value="">None</option>
                {games.map((g) => (
                  <option key={g.id} value={g.id}>
                    {g.name}
                  </option>
                ))}
              </select>
            </Field>
            <Field label="OBS source that shows the game">
              {sources.length > 0 ? (
                <select
                  value={form.obs_capture_source}
                  onChange={(e) => edit({ obs_capture_source: e.target.value })}
                  className={inputClass}
                >
                  <option value="">Choose source…</option>
                  {[...new Set([form.obs_capture_source, ...sources])].filter(Boolean).map((src) => (
                    <option key={src} value={src}>
                      {src}
                    </option>
                  ))}
                </select>
              ) : (
                <input
                  type="text"
                  value={form.obs_capture_source}
                  onChange={(e) => edit({ obs_capture_source: e.target.value })}
                  placeholder="Connect OBS to see a list"
                  className={inputClass}
                />
              )}
            </Field>
          </div>
          {form.game_type ? (
            <CheckRow
              label="Save players' songs as clips"
              hint="For players with a linked AMPass and Auto-save turned on. Clips delete after 24 hours."
              checked={!form.auto_save_disabled}
              onChange={(on) => edit({ auto_save_disabled: !on })}
            />
          ) : null}
          <CheckRow
            label="Low-bandwidth live view"
            hint="Streams live view in 720p to save the cab's upload speed. Clips keep full quality."
            checked={form.low_bitrate_preview}
            onChange={(on) => edit({ low_bitrate_preview: on })}
          />
          <button type="submit" disabled={!dirty || saving} className={primaryButton}>
            {saving ? "Saving…" : "Save"}
          </button>
        </form>

        <div className="space-y-3 border-t border-border/70 pt-4">
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              disabled={Boolean(noDetection) || job?.running}
              onClick={() => void runJob("detection", () => api.testCabDetection(cab.id), 45_000)}
              className={plainButton}
            >
              Test detection
            </button>
            <button
              type="button"
              disabled={Boolean(noSplit) || job?.running}
              onClick={() => void runJob("split", () => api.splitDVR(cab.id), 90_000)}
              className={plainButton}
            >
              Test recording
            </button>
            <button
              type="button"
              disabled={!cab.online || job?.running}
              onClick={restart}
              className={plainButton}
            >
              Restart
            </button>
          </div>
          {noDetection || noSplit ? (
            <p className="text-xs text-subtle">{noDetection || noSplit}</p>
          ) : null}
          {job ? <Notice tone={job.tone}>{job.message}</Notice> : null}
          {job?.detection ? <DetectionResult result={job.detection} /> : null}
        </div>

        <div className="space-y-3 border-t border-border/70 pt-4">
          {token ? (
            <div className="space-y-2">
              <p className="text-xs leading-relaxed text-amber-200">
                New token for {cab.name}. Copy it now, because it is shown only once. On the
                cab&apos;s PC, run{" "}
                <code className="font-mono text-ink">stream-cab-daemon.exe setup</code> and enter it
                with the server URL {publicURL}.
              </p>
              <CopyRow text={token} />
            </div>
          ) : null}
          <div className="flex flex-wrap gap-2">
            <button type="button" onClick={rotateToken} className={plainButton}>
              New token
            </button>
            <button type="button" onClick={deleteCab} className={dangerButton}>
              Delete cab
            </button>
          </div>
        </div>
      </div>
    </CollapsibleCard>
  );
}

function finishedJob(kind: Job, command: CommandStatus): JobState {
  if (command.status === "failed") {
    const reason = (command.error_message || command.status_detail || "").trim();
    if (/timed out waiting for cab daemon/i.test(reason)) {
      return { running: false, tone: "warn", message: UNKNOWN_RESULT };
    }
    if (/unsupported command type/i.test(reason)) {
      return {
        running: false,
        tone: "err",
        message: "This cab's version is too old for that. Wait for it to update, or update it on the PC.",
      };
    }
    return { running: false, tone: "err", message: reason || "The cab could not do that." };
  }
  if (command.status !== "done") return { running: false, tone: "warn", message: UNKNOWN_RESULT };
  switch (kind) {
    case "restart":
      return {
        running: false,
        tone: "ok",
        message: "Restarting. The cab shows as online again above once it is back.",
      };
    case "split":
      return {
        running: false,
        tone: "ok",
        message: command.status_detail || "Recording works: OBS started a new file.",
      };
    case "detection": {
      let detection: TestDetectionResult | undefined;
      try {
        if (command.result_json) detection = JSON.parse(command.result_json) as TestDetectionResult;
      } catch {
        // The message below still says how the test went.
      }
      return {
        running: false,
        tone: "ok",
        message: command.status_detail || "Detection test finished.",
        detection,
      };
    }
  }
}

function CheckRow({
  label,
  hint,
  checked,
  onChange,
}: {
  label: string;
  hint: string;
  checked: boolean;
  onChange: (next: boolean) => void;
}) {
  return (
    <label className="flex min-h-11 cursor-pointer items-start gap-3 py-1">
      <input
        type="checkbox"
        checked={checked}
        onChange={(e) => onChange(e.target.checked)}
        className="mt-0.5 h-4 w-4 shrink-0 cursor-pointer accent-accent"
      />
      <span className="min-w-0">
        <span className="block text-sm font-medium text-ink">{label}</span>
        <span className="block text-xs text-subtle">{hint}</span>
      </span>
    </label>
  );
}
