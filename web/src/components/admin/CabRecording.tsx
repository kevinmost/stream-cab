import { useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import type { AdminCabSummary } from "../../types";
import { useConfirmDialog } from "../ConfirmDialog";
import { obsStateSummary } from "./CabSetupChecklist";
import { whyNotControllable } from "./CabStorageSettings";
import {
  type Act,
  Field,
  inputClass,
  Notice,
  plainButton,
  primaryButton,
  Switch,
} from "./ui";
import { useCabJob } from "./useCabJob";

const SPLIT_CHOICES = [3, 5, 10, 15];

export function CabRecording({
  api,
  cab,
  act,
  onRefresh,
}: {
  api: ArcadeAPI;
  cab: AdminCabSummary;
  act: Act;
  onRefresh?: () => void | Promise<void>;
}) {
  const [split, setSplit] = useState<number | null>(null);
  const [saving, setSaving] = useState(false);
  const { job, runJob } = useCabJob(api);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();

  const blocked = whyNotControllable(cab);
  const splitMinutes = split ?? cab.split_minutes;
  const choices = [...new Set([...SPLIT_CHOICES, cab.split_minutes])].sort((a, b) => a - b);
  const changes = cab.obs_changes;

  const setKeepRecording = async (on: boolean) => {
    if (
      !on &&
      !(await confirm({
        title: `Stop recording on ${cab.name}?`,
        message:
          "Live view stops and no new clips are saved until you turn it back on. Footage that is already saved stays for its usual time.",
        confirmLabel: "Stop recording",
      }))
    ) {
      return;
    }
    await act(() => api.updateCabRecording(cab.id, { keep_recording: on }));
  };

  const saveSplit = async () => {
    setSaving(true);
    const ok = await act(() => api.updateCabRecording(cab.id, { split_minutes: splitMinutes }));
    setSaving(false);
    if (ok) setSplit((now) => (now === splitMinutes ? null : now));
  };

  const applyRecommended = async () => {
    const list = changes
      .map((c) => `• ${c.label}: ${c.current || "not set"} → ${c.desired}`)
      .join("\n");
    if (
      await confirm({
        title: `Change these OBS settings on ${cab.name}?`,
        message: `${list}\n\nRecording pauses for a few seconds.`,
        confirmLabel: "Change settings",
        tone: "warn",
      })
    ) {
      void runJob("configure", () => api.configureOBS(cab.id), 65_000, onRefresh);
    }
  };

  return (
    <div className="space-y-3 border-t border-border/70 pt-4">
      <h4 className="text-sm font-semibold text-ink">Recording</h4>
      {blocked ? <p className="text-xs text-subtle">{blocked}</p> : null}
      <fieldset disabled={Boolean(blocked)} className="space-y-3 disabled:opacity-60">
        <div>
          <Switch
            label="Keep recording"
            checked={cab.keep_recording}
            disabled={Boolean(blocked)}
            onChange={setKeepRecording}
          />
          <p className="text-xs text-subtle">
            Starts OBS recording again whenever it stops. Takes effect right away.
          </p>
        </div>

        <form
          className="flex flex-wrap items-end gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            void saveSplit();
          }}
        >
          <Field label="Start a new recording file every">
            <select
              value={splitMinutes}
              onChange={(e) => setSplit(Number(e.target.value))}
              className={inputClass}
            >
              {choices.map((m) => (
                <option key={m} value={m}>
                  {m} minutes
                </option>
              ))}
            </select>
          </Field>
          <button
            type="submit"
            disabled={splitMinutes === cab.split_minutes || saving}
            className={primaryButton}
          >
            {saving ? "Saving…" : "Save length"}
          </button>
        </form>
        <p className="text-xs text-subtle">
          Saving a new length pauses recording for a few seconds.
        </p>

        {blocked ? null : !cab.obs_connected ? (
          <div className="space-y-2">
            <p className="text-xs text-amber-200">{obsStateSummary(cab)}</p>
            {cab.obs_state === "not_running" ? (
              <button
                type="button"
                disabled={job?.running}
                onClick={() =>
                  void runJob("launch_obs", () => api.launchOBS(cab.id), 65_000, onRefresh)
                }
                className={plainButton}
              >
                Launch OBS
              </button>
            ) : cab.obs_state === "websocket_disabled" || cab.obs_state === "auth_failed" ? (
              <button
                type="button"
                disabled={job?.running}
                onClick={async () => {
                  if (
                    await confirm({
                      title:
                        cab.obs_state === "websocket_disabled"
                          ? `Enable WebSocket and restart OBS on ${cab.name}?`
                          : `Reset WebSocket and restart OBS on ${cab.name}?`,
                      message:
                        "OBS will close normally (never force-killed), update its WebSocket config, and relaunch. Aborts if OBS is live streaming or refuses to close.",
                      confirmLabel: "Restart OBS",
                      tone: "warn",
                    })
                  ) {
                    void runJob("restart_obs", () => api.restartOBS(cab.id), 65_000, onRefresh);
                  }
                }}
                className={plainButton}
              >
                {cab.obs_state === "websocket_disabled"
                  ? "Enable WebSocket & restart OBS"
                  : "Reset WebSocket & restart OBS"}
              </button>
            ) : null}
          </div>
        ) : changes.length === 0 ? (
          <div className="space-y-2">
            <p className="text-xs text-emerald-200">OBS uses the recommended settings.</p>
            {cab.obs_restart_required ? (
              <div className="space-y-2">
                <p className="text-xs text-amber-200">
                  Restart OBS once so the switch from Simple to Advanced mode takes effect.
                </p>
                <button
                  type="button"
                  disabled={job?.running}
                  onClick={async () => {
                    if (
                      await confirm({
                        title: `Restart OBS on ${cab.name} to finish setup?`,
                        message:
                          "OBS will close normally and relaunch so MKV splitting takes effect. Aborts if OBS is live streaming.",
                        confirmLabel: "Restart OBS",
                        tone: "warn",
                      })
                    ) {
                      void runJob("restart_obs", () => api.restartOBS(cab.id), 65_000, onRefresh);
                    }
                  }}
                  className={plainButton}
                >
                  Restart OBS to finish setup
                </button>
              </div>
            ) : null}
          </div>
        ) : (
          <div className="space-y-2">
            <p className="text-xs font-medium text-amber-200">
              {changes.length === 1
                ? "1 OBS setting should change:"
                : `${changes.length} OBS settings should change:`}
            </p>
            <ul className="space-y-1 text-xs text-muted">
              {changes.map((c) => (
                <li key={c.label} className="break-words">
                  <span className="font-medium text-ink">{c.label}:</span> {c.current || "not set"} →{" "}
                  {c.desired}
                </li>
              ))}
            </ul>
            <button
              type="button"
              disabled={job?.running}
              onClick={() => void applyRecommended()}
              className={plainButton}
            >
              Apply recommended settings
            </button>
          </div>
        )}
      </fieldset>
      {job ? <Notice tone={job.tone}>{job.message}</Notice> : null}
      {confirmDialog}
    </div>
  );
}
