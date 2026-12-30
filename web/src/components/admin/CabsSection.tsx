import { useEffect, useId, useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import { formatSeenAgo, slugify } from "../../lib/hub";
import { formatClipRetention, formatGB, formatHours, lowDiskBytes } from "../../lib/storage";
import type { AdminCabSummary, GameProfile } from "../../types";
import { type Chip, cabStatus, CollapsibleCard } from "../CollapsibleCard";
import { type ConfirmDialogOptions, useConfirmDialog } from "../ConfirmDialog";
import { CabDiagnostics } from "./CabDiagnostics";
import { CabLogViewer } from "./CabLogViewer";
import { CabRecording } from "./CabRecording";
import { CabSaveBar } from "./CabSaveBar";
import {
  type CabBasics,
  cabChanges,
  type CabEdits,
  NO_EDITS,
  savedBasics,
  type SettingsGroup,
  withoutSaved,
} from "./cabSettings";
import { CabSetupChecklist } from "./CabSetupChecklist";
import { CabStorageSettings } from "./CabStorageSettings";
import { type CabTab, CabTabList, CabTabPanel } from "./CabTabs";
import { DetectionResult } from "./DetectionResult";
import { PairPC } from "./PairPC";
import {
  type Act,
  cardClass,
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
  act: Act;
  onRefresh: () => void | Promise<void>;
  openCabID: string;
  onOpenCab: (cabID: string) => void;
  /** The open tab. It stays the same when another cab is opened, to compare them. */
  tab: CabTab;
  onTab: (tab: CabTab) => void;
}

export function CabsSection({ cabs, publicURL, openCabID, onOpenCab, ...rest }: CabsSectionProps) {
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
          publicURL={publicURL}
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
  publicURL,
  onPaired,
}: Pick<CabsSectionProps, "api" | "act" | "cabs" | "publicURL"> & {
  onPaired: (cabID: string) => void;
}) {
  const [name, setName] = useState("");
  const [customID, setCustomID] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState<{ id: string; name: string } | null>(null);
  const id = customID ?? slugify(name, 49);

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
      setCreated({ id: res.cab.id, name: res.cab.name });
    });
    setCreating(false);
  };

  return (
    <div className={`${cardClass} space-y-5 p-4 sm:p-5`}>
      {created ? (
        <Notice tone="ok">
          {created.name} is added. Waiting for its PC to connect. This card opens automatically once
          it pairs.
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

      {created ? <PairPC api={api} cabID={created.id} publicURL={publicURL} act={act} /> : null}

      <details className="text-xs leading-relaxed text-muted">
        <summary className="min-h-8 cursor-pointer font-medium text-ink">
          Advanced / manual setup
        </summary>
        <p className="mt-1">
          The daemon automatically syncs OBS WebSocket settings and reports any missing setup in the
          cab&apos;s checklist. For manual fallback on the PC, use{" "}
          <code className="font-mono text-ink">stream-cab-daemon.exe configure-obs</code>.
        </p>
      </details>
    </div>
  );
}

type CabCardProps = Pick<
  CabsSectionProps,
  "api" | "games" | "daemonVersion" | "publicURL" | "act" | "onRefresh" | "tab" | "onTab"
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
  act,
  onRefresh,
  tab,
  onTab,
  open,
  onToggle,
  confirm,
}: CabCardProps) {
  // Kept here, so that closing the card does not undo them.
  const [edits, setEdits] = useState<CabEdits>(NO_EDITS);
  const [saving, setSaving] = useState(false);
  const formID = useId();
  const [pairing, setPairing] = useState(false);
  const { job, runJob } = useCabJob(api);
  const isGone = useIsGone();

  const saved = savedBasics(cab);
  const form: CabBasics = { ...saved, ...edits.basics };
  const changes = cabChanges(cab, edits);
  const dirty = changes.labels.length > 0;
  const editBasics = (patch: Partial<CabBasics>) =>
    setEdits((prev) => ({ ...prev, basics: { ...prev.basics, ...patch } }));

  const status = cabStatus(cab);
  const chips: Chip[] = [status];
  const lowDisk = lowDiskBytes(cab.online ? cab.storage : undefined);
  if (lowDisk !== null) {
    chips.push({ label: `${formatGB(lowDisk)} free`, tone: cab.low_space ? "danger" : "warn" });
  }
  if (cab.recording_error) chips.push({ label: "Recording problem", tone: "warn" });
  if (dirty) chips.push({ label: "Unsaved changes", tone: "warn" });

  const save = async () => {
    const { send, problem, footageLostHours } = changes;
    if (saving || problem || Object.keys(send).length === 0) return;
    if (
      footageLostHours > 0 &&
      send.storage &&
      !(await confirm({
        title: `Keep only ${formatHours(send.storage.live_retention_hours)} of live view on ${cab.name}?`,
        message: `This deletes about ${formatHours(footageLostHours)} of footage. Saved clips stay.`,
        confirmLabel: "Delete footage",
      }))
    ) {
      return;
    }
    if (isGone()) return;
    setSaving(true);
    const done: SettingsGroup[] = [];
    const ok = await act(async () => {
      if (send.basics) {
        await api.updateCab(cab.id, send.basics);
        done.push("basics");
      }
      if (send.storage) {
        await api.updateCabStorage(cab.id, send.storage);
        done.push("storage");
      }
      if (send.splitMinutes !== undefined) {
        await api.updateCabRecording(cab.id, { split_minutes: send.splitMinutes });
        done.push("splitMinutes");
      }
    });
    // After an error, the page still has the old values for what did get saved.
    if (!ok && done.length > 0) await onRefresh();
    setSaving(false);
    setEdits((now) => withoutSaved(now, edits, done));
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
          act={act}
          onRefresh={onRefresh}
        />

        <div className="space-y-4">
          <CabTabList
            cabID={cab.id}
            tab={tab}
            onTab={onTab}
            attention={lowDisk !== null ? { storage: "low disk space" } : {}}
          />
          {/* noValidate: the browser cannot point at a field on a hidden tab. The save bar says what is wrong. */}
          <form
            id={formID}
            noValidate
            onSubmit={(e) => {
              e.preventDefault();
              void save();
            }}
          >
            <CabTabPanel cabID={cab.id} id="setup" tab={tab}>
              <div className="space-y-3">
                <Field label="Name">
                  <input
                    type="text"
                    maxLength={80}
                    value={form.name}
                    onChange={(e) => editBasics({ name: e.target.value })}
                    className={inputClass}
                  />
                </Field>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <Field label="Game to detect">
                    <select
                      value={form.game_type}
                      onChange={(e) => editBasics({ game_type: e.target.value })}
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
                        onChange={(e) => editBasics({ obs_capture_source: e.target.value })}
                        className={inputClass}
                      >
                        <option value="">Choose source…</option>
                        {[...new Set([form.obs_capture_source, ...sources])]
                          .filter(Boolean)
                          .map((src) => (
                            <option key={src} value={src}>
                              {src}
                            </option>
                          ))}
                      </select>
                    ) : (
                      <input
                        type="text"
                        value={form.obs_capture_source}
                        onChange={(e) => editBasics({ obs_capture_source: e.target.value })}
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
                    onChange={(on) => editBasics({ auto_save_disabled: !on })}
                  />
                ) : null}
                <CheckRow
                  label="Low-bandwidth live view"
                  hint="Streams live view in 720p to save the cab's upload speed. Clips keep full quality."
                  checked={form.low_bitrate_preview}
                  onChange={(on) => editBasics({ low_bitrate_preview: on })}
                />
              </div>
            </CabTabPanel>
            <CabTabPanel cabID={cab.id} id="storage" tab={tab}>
              <CabStorageSettings
                cab={cab}
                edits={edits.storage}
                onEdit={(patch) =>
                  setEdits((prev) => ({ ...prev, storage: { ...prev.storage, ...patch } }))
                }
              />
            </CabTabPanel>
            <CabTabPanel cabID={cab.id} id="recording" tab={tab}>
              <CabRecording
                api={api}
                cab={cab}
                act={act}
                confirm={confirm}
                splitMinutes={edits.splitMinutes ?? cab.split_minutes}
                onSplitMinutes={(splitMinutes) => setEdits((prev) => ({ ...prev, splitMinutes }))}
              />
            </CabTabPanel>
          </form>
          <CabTabPanel cabID={cab.id} id="tools" tab={tab}>
            <div className="space-y-5">
              <div className="space-y-3">
                <div className="flex flex-wrap gap-2">
                  <button
                    type="button"
                    disabled={Boolean(noDetection) || job?.running}
                    onClick={() =>
                      void runJob("detection", () => api.testCabDetection(cab.id), 45_000)
                    }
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
                  {/* An offline cab has the same steps in its setup checklist. */}
                  {cab.online ? (
                    <button
                      type="button"
                      aria-expanded={pairing}
                      onClick={() => setPairing((prev) => !prev)}
                      className={plainButton}
                    >
                      Pair another PC
                    </button>
                  ) : null}
                </div>
                {noDetection || noSplit ? (
                  <p className="text-xs text-subtle">{noDetection || noSplit}</p>
                ) : null}
                {job ? <Notice tone={job.tone}>{job.message}</Notice> : null}
                {job?.detection ? <DetectionResult result={job.detection} /> : null}
                {pairing && cab.online ? (
                  <div className="space-y-3 rounded-md border border-border bg-bg p-3.5">
                    <p className="text-sm font-medium text-ink">
                      The current PC keeps working until the new one pairs.
                    </p>
                    <PairPC api={api} cabID={cab.id} publicURL={publicURL} act={act} />
                  </div>
                ) : null}
              </div>

              <CabDiagnostics api={api} cab={cab} act={act} />
              <CabLogViewer api={api} cab={cab} visible={tab === "tools"} />
            </div>
          </CabTabPanel>
        </div>

        <CabSaveBar
          changes={changes}
          formID={formID}
          saving={saving}
          onDiscard={() => setEdits(NO_EDITS)}
        />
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
