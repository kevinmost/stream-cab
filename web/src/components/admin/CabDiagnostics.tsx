import type { ArcadeAPI } from "../../lib/api";
import type { AdminCabSummary } from "../../types";
import { type Act, Notice, plainButton, Switch } from "./ui";
import { useCabJob } from "./useCabJob";

/** Longer than most cabs need. The cab goes on sending if this page stops waiting. */
const SEND_LOGS_TIMEOUT_MS = 10 * 60_000;

/** Whether this cab sends its diagnostic log to Stream Cab, and a button to send it once. */
export function CabDiagnostics({
  api,
  cab,
  act,
}: {
  api: ArcadeAPI;
  cab: AdminCabSummary;
  act: Act;
}) {
  const { job, runJob } = useCabJob(api);
  const cannotSend = !cab.online
    ? "Recent logs can be sent once this cab is online."
    : !cab.logs_supported
      ? "This cab has to update Stream Cab before it can send logs."
      : "";

  return (
    <div className="space-y-3 border-t border-border/70 pt-4">
      <h4 className="text-sm font-semibold text-ink">Diagnostic logs</h4>
      <div>
        <Switch
          label="Send diagnostic logs to Stream Cab"
          checked={cab.log_upload}
          onChange={(on) => act(() => api.updateCabLogUpload(cab.id, on))}
        />
        <p className="text-xs leading-relaxed text-subtle">
          Helps the people who run Stream Cab find out why a recording or clip went wrong. Logs are
          deleted after 14 days. They never include player names, game tags, video, or audio.
        </p>
      </div>
      <div className="space-y-1.5">
        <button
          type="button"
          disabled={Boolean(cannotSend) || job?.running}
          onClick={() => void runJob("send_logs", () => api.sendCabLogs(cab.id), SEND_LOGS_TIMEOUT_MS)}
          className={plainButton}
        >
          {job?.running ? "Sending…" : "Send recent logs"}
        </button>
        <p className="text-xs leading-relaxed text-subtle">
          {cannotSend || "Sends the last 14 days once. The switch above stays as it is."}
        </p>
      </div>
      {job ? <Notice tone={job.tone}>{job.message}</Notice> : null}
    </div>
  );
}
