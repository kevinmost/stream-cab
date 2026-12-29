import { useId, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { formatSeenAgo } from "../../lib/hub";
import { formatClipRetention, formatGB, lowDiskBytes } from "../../lib/storage";
import type { AdminCabSummary, GameProfile } from "../../types";
import { type Chip, cabStatus, CollapsibleCard } from "../CollapsibleCard";
import { type ConfirmDialogOptions, useConfirmDialog } from "../ConfirmDialog";
import { CabRecording } from "./CabRecording";
import { CabStorageSettings } from "./CabStorageSettings";
import { DetectionResult } from "./DetectionResult";
import {
  type Act,
  cardClass,
  CopyRow,
  Field,
  inputClass,
  Notice,
  plainButton,
  primaryButton,
  SectionHeading,
  useIsGone,
} from "./ui";
import { useCabJob } from "./useCabJob";

export interface CabsSectionProps {
  api: ArcadeAPI;
  cabs: AdminCabSummary[];
  games: GameProfile[];
  daemonVersion: string;
  publicURL: string;
  githubRepo: string;
  act: Act;
  openCabID: string;
  onOpenCab: (cabID: string) => void;
}

export function CabsSection({
  cabs,
  publicURL,
  githubRepo,
  openCabID,
  onOpenCab,
  ...rest
}: CabsSectionProps) {
  const headingId = useId();
  const [adding, setAdding] = useState(false);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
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
        <AddCab
          api={rest.api}
          act={rest.act}
          daemonVersion={rest.daemonVersion}
          publicURL={publicURL}
          githubRepo={githubRepo}
        />
      ) : null}
      {cabs.map((cab) => (
        <CabCard
          key={cab.id}
          {...rest}
          cab={cab}
          open={openCabID === cab.id}
          onToggle={() => onOpenCab(openCabID === cab.id ? "" : cab.id)}
          confirm={confirm}
        />
      ))}
      {cabs.length === 0 && !adding ? (
        <p className={`${cardClass} px-4 py-6 text-center text-sm text-muted`}>
          No cabs yet. Add one to start recording.
        </p>
      ) : null}
      {confirmDialog}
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
  daemonVersion,
  publicURL,
  githubRepo,
}: Pick<CabsSectionProps, "api" | "act" | "daemonVersion" | "publicURL" | "githubRepo">) {
  const [name, setName] = useState("");
  const [customID, setCustomID] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<{ name: string; token: string } | null>(null);
  const id = customID ?? slugify(name);
  const installerRef = /^v\d+\.\d+\.\d+$/.test(daemonVersion) ? daemonVersion : "main";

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
            text={`irm https://raw.githubusercontent.com/${githubRepo || "kevinmost/stream-cab"}/${installerRef}/scripts/install-daemon.ps1 | iex`}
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

type CabCardProps = Pick<CabsSectionProps, "api" | "games" | "daemonVersion" | "act"> & {
  cab: AdminCabSummary;
  open: boolean;
  onToggle: () => void;
  confirm: (options: ConfirmDialogOptions) => Promise<boolean>;
};

function CabCard({
  api,
  cab,
  games,
  daemonVersion,
  act,
  open,
  onToggle,
  confirm,
}: CabCardProps) {
  // Only what was typed, so that a reload does not undo it. Kept here so closing the card does not either.
  const [edits, setEdits] = useState<Partial<CabForm>>({});
  const [saving, setSaving] = useState(false);
  const { job, runJob } = useCabJob(api);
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
  const lowDisk = lowDiskBytes(cab.online ? cab.storage : undefined);
  if (lowDisk !== null) {
    chips.push({ label: `${formatGB(lowDisk)} free`, tone: cab.low_space ? "danger" : "warn" });
  }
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

  const restart = async () => {
    const confirmed = await confirm({
      title: `Restart Stream Cab on ${cab.name}?`,
      message:
        "It goes offline for a moment while OBS keeps recording. If it does not come back, someone has to start it on the PC.",
      confirmLabel: "Restart",
      tone: "warn",
    });
    if (!confirmed || isGone()) return;
    void runJob("restart", () => api.restartCab(cab.id), 45_000);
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
              hint={`For players with a linked AMPass and Auto-save turned on. Clips delete after ${formatClipRetention(cab.clip_retention_days)}.`}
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

        <CabStorageSettings api={api} cab={cab} act={act} />
        <CabRecording api={api} cab={cab} act={act} />

        <div className="space-y-3 border-t border-border/70 pt-4">
          <h4 className="text-sm font-semibold text-ink">Tests</h4>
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
              onClick={() => void restart()}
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
      </div>
    </CollapsibleCard>
  );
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
