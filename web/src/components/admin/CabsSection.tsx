import { useEffect, useId, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { formatSeenAgo, slugify } from "../../lib/hub";
import { formatClipRetention, formatGB, lowDiskBytes } from "../../lib/storage";
import type { AdminCabSummary, GameProfile } from "../../types";
import { type Chip, cabStatus, CollapsibleCard } from "../CollapsibleCard";
import { type ConfirmDialogOptions, useConfirmDialog } from "../ConfirmDialog";
import { CabDiagnostics } from "./CabDiagnostics";
import { CabLogViewer } from "./CabLogViewer";
import { CabRecording } from "./CabRecording";
import { CabSetupChecklist, installOneLiner } from "./CabSetupChecklist";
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
  onRefresh: () => void | Promise<void>;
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
          cabs={cabs}
          daemonVersion={rest.daemonVersion}
          publicURL={publicURL}
          githubRepo={githubRepo}
          onPaired={(cabID) => {
            setAdding(false);
            onOpenCab(cabID);
          }}
        />
      ) : null}
      {cabs.map((cab) => (
        <CabCard
          key={cab.id}
          {...rest}
          publicURL={publicURL}
          githubRepo={githubRepo}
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

function AddCab({
  api,
  act,
  cabs,
  daemonVersion,
  publicURL,
  githubRepo,
  onPaired,
}: Pick<CabsSectionProps, "api" | "act" | "cabs" | "daemonVersion" | "publicURL" | "githubRepo"> & {
  onPaired: (cabID: string) => void;
}) {
  const [name, setName] = useState("");
  const [customID, setCustomID] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [regenerating, setRegenerating] = useState(false);
  const [created, setCreated] = useState<{
    id: string;
    name: string;
    pairingCode: string;
    expiresAt?: string;
  } | null>(null);
  const id = customID ?? slugify(name, 49);
  const oneLiner = installOneLiner(publicURL, githubRepo, daemonVersion);

  useEffect(() => {
    if (!created) return;
    if (cabs.some((c) => c.id === created.id && c.online)) {
      onPaired(created.id);
    }
  }, [cabs, created, onPaired]);

  const create = async () => {
    setCreating(true);
    await act(async () => {
      const res = await api.createCab({ id, name: name.trim() });
      setCreated({
        id: res.cab.id,
        name: res.cab.name,
        pairingCode: res.pairing_code ?? "",
        expiresAt: res.pairing_expires_at,
      });
    });
    setCreating(false);
  };

  const regenerate = async () => {
    if (!created) return;
    setRegenerating(true);
    await act(async () => {
      const res = await api.createCabPairingCode(created.id);
      setCreated((prev) =>
        prev ? { ...prev, pairingCode: res.pairing_code, expiresAt: res.expires_at } : prev,
      );
    });
    setRegenerating(false);
  };

  return (
    <div className={`${cardClass} space-y-5 p-4 sm:p-5`}>
      {created ? (
        <Notice tone="ok">
          {created.name} is added. Waiting for its PC to connect — this card opens automatically
          once it pairs.
        </Notice>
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
                pattern="[a-z0-9][a-z0-9-]*[a-z0-9]"
                title="Lowercase letters, numbers, and hyphens (2–49 characters)"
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
          <CopyRow text={oneLiner} />
        </li>
        <li className="space-y-2">
          <p>When it asks for the pairing code, enter:</p>
          {created ? (
            <div className="space-y-2">
              <CopyRow text={created.pairingCode} />
              <div className="flex flex-wrap items-center gap-3">
                <p className="text-xs text-amber-200">
                  Single-use · valid for 15 minutes
                  {created.expiresAt
                    ? ` (until ${new Date(created.expiresAt).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })})`
                    : ""}
                  .
                </p>
                <button
                  type="button"
                  disabled={regenerating}
                  onClick={() => void regenerate()}
                  className={plainButton}
                >
                  {regenerating ? "Generating…" : "New code"}
                </button>
              </div>
            </div>
          ) : (
            <p className="text-xs text-subtle">
              A short pairing code appears here once you add the cab.
            </p>
          )}
        </li>
      </ol>

      <details className="text-xs leading-relaxed text-muted">
        <summary className="min-h-8 cursor-pointer font-medium text-ink">
          Advanced / manual setup
        </summary>
        <p className="mt-1">
          The daemon automatically syncs OBS WebSocket settings and reports any missing setup in the
          cab&apos;s checklist. For manual fallback on the PC, use{" "}
          <code className="font-mono text-ink">stream-cab-daemon.exe setup</code> or{" "}
          <code className="font-mono text-ink">configure-obs</code>.
        </p>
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

type CabCardProps = Pick<
  CabsSectionProps,
  "api" | "games" | "daemonVersion" | "publicURL" | "githubRepo" | "act" | "onRefresh"
> & {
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
  publicURL,
  githubRepo,
  act,
  onRefresh,
  open,
  onToggle,
  confirm,
}: CabCardProps) {
  // Only what was typed, so that a reload does not undo it. Kept here so closing the card does not either.
  const [edits, setEdits] = useState<Partial<CabForm>>({});
  const [saving, setSaving] = useState(false);
  const [pairing, setPairing] = useState<{ code: string; expiresAt: string } | null>(null);
  const [pairingBusy, setPairingBusy] = useState(false);
  const { job, runJob } = useCabJob(api);
  const isGone = useIsGone();

  const generatePairingCode = async () => {
    setPairingBusy(true);
    await act(async () => {
      const res = await api.createCabPairingCode(cab.id);
      setPairing({ code: res.pairing_code, expiresAt: res.expires_at });
    });
    setPairingBusy(false);
  };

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

        <CabSetupChecklist
          api={api}
          cab={cab}
          publicURL={publicURL}
          githubRepo={githubRepo}
          daemonVersion={daemonVersion}
          act={act}
          onRefresh={onRefresh}
          onGeneratePairingCode={() => void generatePairingCode()}
        />

        {pairing ? (
          <div className="space-y-2 rounded-xl border border-accent/35 bg-accent/5 p-3.5 text-xs text-muted">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="font-semibold text-ink">
                New pairing code (keeps the current PC online until redeemed)
              </span>
              <button type="button" onClick={() => setPairing(null)} className={plainButton}>
                Dismiss
              </button>
            </div>
            <CopyRow text={pairing.code} />
            <p className="text-amber-200">
              Single-use · valid until{" "}
              {new Date(pairing.expiresAt).toLocaleTimeString([], {
                hour: "numeric",
                minute: "2-digit",
              })}
              . Run this on the PC to pair:
            </p>
            <CopyRow text={installOneLiner(publicURL, githubRepo, daemonVersion)} />
          </div>
        ) : null}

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
              hint={`For players with a linked game tag and Auto-save turned on. Clips delete after ${formatClipRetention(cab.clip_retention_days)}.`}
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
        <CabRecording api={api} cab={cab} act={act} onRefresh={onRefresh} />

        <div className="space-y-3 border-t border-border/70 pt-4">
          <h4 className="text-sm font-semibold text-ink">Tests &amp; pairing</h4>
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
            <button
              type="button"
              disabled={pairingBusy}
              onClick={() => void generatePairingCode()}
              className={plainButton}
            >
              {pairingBusy ? "Generating…" : "Generate pairing code"}
            </button>
          </div>
          {noDetection || noSplit ? (
            <p className="text-xs text-subtle">{noDetection || noSplit}</p>
          ) : null}
          {job ? <Notice tone={job.tone}>{job.message}</Notice> : null}
          {job?.detection ? <DetectionResult result={job.detection} /> : null}
        </div>

        <CabDiagnostics api={api} cab={cab} act={act} />

        <CabLogViewer api={api} cab={cab} />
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
