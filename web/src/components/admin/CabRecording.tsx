import type { ArcadeAPI } from "../../lib/api";
import type { AdminCabSummary } from "../../types";
import type { ConfirmDialogOptions } from "../ConfirmDialog";
import { obsStateSummary } from "./CabSetupChecklist";
import { whyNotControllable } from "./cabSettings";
import { type Act, Field, inputClass, Switch } from "./ui";

const SPLIT_CHOICES = [3, 5, 10, 15];

export function CabRecording({
  api,
  cab,
  act,
  confirm,
  splitMinutes,
  onSplitMinutes,
}: {
  api: ArcadeAPI;
  cab: AdminCabSummary;
  act: Act;
  confirm: (options: ConfirmDialogOptions) => Promise<boolean>;
  splitMinutes: number;
  onSplitMinutes: (minutes: number) => void;
}) {
  const blocked = whyNotControllable(cab);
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

  return (
    <div className="space-y-4">
      {blocked ? <p className="text-xs text-subtle">{blocked}</p> : null}
      <fieldset disabled={Boolean(blocked)} className="space-y-4 disabled:opacity-60">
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

        <div className="space-y-1.5 sm:max-w-xs">
          <Field label="Start a new recording file every">
            <select
              value={splitMinutes}
              onChange={(e) => onSplitMinutes(Number(e.target.value))}
              className={inputClass}
            >
              {choices.map((m) => (
                <option key={m} value={m}>
                  {m} minutes
                </option>
              ))}
            </select>
          </Field>
          <p className="text-xs text-subtle">
            Saving a new length pauses recording for a few seconds.
          </p>
        </div>
      </fieldset>

      {/* The setup checklist at the top of the card has the buttons that fix these. */}
      {blocked ? null : !cab.obs_connected ? (
        <p className="text-xs text-warn-ink">{obsStateSummary(cab)}</p>
      ) : changes.length > 0 ? (
        <div className="space-y-2">
          <p className="text-xs font-medium text-warn-ink">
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
          <p className="text-xs text-subtle">The setup checklist above can change this for you.</p>
        </div>
      ) : cab.obs_restart_required ? (
        <p className="text-xs text-warn-ink">
          Restart OBS once so the switch from Simple to Advanced mode takes effect.
        </p>
      ) : (
        <p className="text-xs text-ok-ink">OBS uses the recommended settings.</p>
      )}
    </div>
  );
}
