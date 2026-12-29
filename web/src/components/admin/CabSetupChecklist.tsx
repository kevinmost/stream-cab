import type { ArcadeAPI } from "../../lib/api";
import type { AdminCabSummary } from "../../types";
import { useConfirmDialog } from "../ConfirmDialog";
import { type Act, CopyRow, Notice, plainButton } from "./ui";
import { useCabJob } from "./useCabJob";

export function installOneLiner(publicURL: string, githubRepo: string, daemonVersion: string): string {
  const installerRef = /^v\d+\.\d+\.\d+$/.test(daemonVersion) ? daemonVersion : "main";
  const repo = githubRepo || "kevinmost/stream-cab";
  const escapedURL = publicURL.replace(/'/g, "''");
  return `$env:STREAM_CAB_SERVER_URL = '${escapedURL}'; irm https://raw.githubusercontent.com/${repo}/${installerRef}/scripts/install-daemon.ps1 | iex`;
}

export interface SetupStep {
  id: "daemon" | "ffmpeg" | "obs" | "dvr" | "game";
  label: string;
  done: boolean;
}

export function computeSetupSteps(cab: AdminCabSummary): SetupStep[] {
  const daemonDone = cab.online;
  const ffmpegDone = cab.online && (!cab.diagnostics_reported || cab.ffmpeg_available);
  const obsDone = cab.online && cab.obs_connected;
  const dvrDone = obsDone && cab.obs_changes.length === 0 && !cab.obs_restart_required;
  const gameDone = Boolean((cab.game_type && cab.obs_capture_source) || cab.setup_game_skipped);
  return [
    { id: "daemon", label: "Daemon online", done: daemonDone },
    { id: "ffmpeg", label: "FFmpeg ready", done: ffmpegDone },
    { id: "obs", label: "OBS Studio connected", done: obsDone },
    { id: "dvr", label: "Recommended DVR settings", done: dvrDone },
    { id: "game", label: "Game & capture source", done: gameDone },
  ];
}

export function obsStateSummary(cab: AdminCabSummary): string {
  switch (cab.obs_state) {
    case "not_installed":
      return cab.obs_detail || "OBS Studio is not installed on this cab PC.";
    case "not_running":
      return cab.obs_detail || "OBS Studio is not running.";
    case "websocket_disabled":
      return cab.obs_detail || "OBS Studio is running with WebSocket Server turned off.";
    case "auth_failed":
      return (
        cab.obs_detail ||
        "OBS WebSocket password did not match. Reset WebSocket & restart OBS to repair it."
      );
    case "connected":
      return "Connected to OBS Studio.";
    default:
      return cab.obs_connected ? "Connected to OBS Studio." : "OBS Studio is not connected.";
  }
}

export interface CabSetupChecklistProps {
  api: ArcadeAPI;
  cab: AdminCabSummary;
  publicURL: string;
  githubRepo: string;
  daemonVersion: string;
  act: Act;
  onRefresh: () => void | Promise<void>;
  onGeneratePairingCode: () => void;
}

export function CabSetupChecklist({
  api,
  cab,
  publicURL,
  githubRepo,
  daemonVersion,
  act,
  onRefresh,
  onGeneratePairingCode,
}: CabSetupChecklistProps) {
  const { job, runJob } = useCabJob(api);
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const steps = computeSetupSteps(cab);
  if (steps.every((s) => s.done)) return null;

  const doneCount = steps.filter((s) => s.done).length;
  const cmd = installOneLiner(publicURL, githubRepo, daemonVersion);

  const confirmRestartOBS = async (title: string, message: string, confirmLabel: string) => {
    const ok = await confirm({ title, message, confirmLabel, tone: "warn" });
    if (!ok) return;
    void runJob("restart_obs", () => api.restartOBS(cab.id), 65_000, onRefresh);
  };

  const applyRecommended = async () => {
    const list = cab.obs_changes
      .map((c) => `• ${c.label}: ${c.current || "not set"} → ${c.desired}`)
      .join("\n");
    const ok = await confirm({
      title: `Change these OBS settings on ${cab.name}?`,
      message: `${list}\n\nRecording pauses for a few seconds.`,
      confirmLabel: "Change settings",
      tone: "warn",
    });
    if (!ok) return;
    void runJob("configure", () => api.configureOBS(cab.id), 65_000, onRefresh);
  };

  return (
    <div className="space-y-3 rounded-xl border border-warn/35 bg-warn/5 p-3.5 sm:p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 className="text-sm font-semibold text-amber-200">
          Setup checklist ({doneCount}/{steps.length})
        </h4>
      </div>

      <ol className="space-y-2.5 text-sm">
        {steps.map((step) => (
          <li key={step.id} className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className={step.done ? "text-emerald-200" : "font-medium text-ink"}>
                <span aria-hidden="true" className="mr-2 inline-block w-4 text-center">
                  {step.done ? "✓" : "○"}
                </span>
                {step.label}
              </span>
              {!step.done && step.id === "daemon" ? (
                <button type="button" onClick={onGeneratePairingCode} className={plainButton}>
                  Generate pairing code
                </button>
              ) : null}
              {!step.done && step.id === "ffmpeg" && cab.online && cab.winget_available ? (
                <button
                  type="button"
                  disabled={job?.running}
                  onClick={() =>
                    void runJob("install_ffmpeg", () => api.installFFmpeg(cab.id), 215_000, onRefresh)
                  }
                  className={plainButton}
                >
                  Install FFmpeg
                </button>
              ) : null}
              {!step.done && step.id === "obs" && cab.online && cab.obs_state === "not_running" ? (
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
              ) : null}
              {!step.done &&
              step.id === "obs" &&
              cab.online &&
              (cab.obs_state === "websocket_disabled" || cab.obs_state === "auth_failed") ? (
                <button
                  type="button"
                  disabled={job?.running}
                  onClick={() =>
                    void confirmRestartOBS(
                      cab.obs_state === "websocket_disabled"
                        ? `Enable WebSocket and restart OBS on ${cab.name}?`
                        : `Reset WebSocket and restart OBS on ${cab.name}?`,
                      "OBS will close normally (never force-killed), update its WebSocket config, and relaunch. Aborts if OBS is live streaming or refuses to close.",
                      "Restart OBS",
                    )
                  }
                  className={plainButton}
                >
                  {cab.obs_state === "websocket_disabled"
                    ? "Enable WebSocket & restart OBS"
                    : "Reset WebSocket & restart OBS"}
                </button>
              ) : null}
              {!step.done &&
              step.id === "dvr" &&
              cab.online &&
              cab.obs_connected &&
              cab.obs_changes.length > 0 ? (
                <button
                  type="button"
                  disabled={job?.running}
                  onClick={() => void applyRecommended()}
                  className={plainButton}
                >
                  Apply recommended settings
                </button>
              ) : null}
              {!step.done &&
              step.id === "dvr" &&
              cab.online &&
              cab.obs_connected &&
              cab.obs_changes.length === 0 &&
              cab.obs_restart_required ? (
                <button
                  type="button"
                  disabled={job?.running}
                  onClick={() =>
                    void confirmRestartOBS(
                      `Restart OBS on ${cab.name} to finish setup?`,
                      "Output Mode switched from Simple to Advanced. OBS will close normally and relaunch so MKV splitting takes effect. Aborts if OBS is live streaming.",
                      "Restart OBS",
                    )
                  }
                  className={plainButton}
                >
                  Restart OBS to finish setup
                </button>
              ) : null}
              {!step.done && step.id === "game" ? (
                <button
                  type="button"
                  onClick={() =>
                    void act(() =>
                      api.updateCab(cab.id, { game_type: "", setup_game_skipped: true }),
                    )
                  }
                  className={plainButton}
                >
                  Skip — DVR only
                </button>
              ) : null}
            </div>

            {!step.done && step.id === "daemon" ? (
              <div className="space-y-1.5 pl-6 text-xs text-muted">
                <p>Run this on the cab&apos;s Windows PC, then enter a pairing code:</p>
                <CopyRow text={cmd} />
              </div>
            ) : null}
            {!step.done && step.id === "ffmpeg" && cab.online && !cab.winget_available ? (
              <p className="pl-6 text-xs text-muted">
                FFmpeg is missing and winget is unavailable. Install FFmpeg manually on the cab PC.
              </p>
            ) : null}
            {!step.done && step.id === "obs" && cab.online ? (
              <p className="pl-6 text-xs text-muted">
                {obsStateSummary(cab)}{" "}
                {cab.obs_state === "not_installed" ? (
                  <a
                    href="https://obsproject.com/download"
                    target="_blank"
                    rel="noreferrer"
                    className="underline hover:text-ink"
                  >
                    Download OBS Studio
                  </a>
                ) : null}
              </p>
            ) : null}
            {!step.done && step.id === "game" ? (
              <p className="pl-6 text-xs text-muted">
                Pick a game and OBS capture source below, or skip if this cab only needs DVR.
              </p>
            ) : null}
          </li>
        ))}
      </ol>

      {job ? <Notice tone={job.tone}>{job.message}</Notice> : null}
      {confirmDialog}
    </div>
  );
}
