import { useState } from "react";
import type { ArcadeAPI } from "../../lib/api";
import type { CommandStatus, TestDetectionResult } from "../../types";
import { followCommand, type NoticeTone, useIsGone } from "./ui";

export type Job =
  | "detection"
  | "split"
  | "restart"
  | "configure"
  | "launch_obs"
  | "restart_obs"
  | "install_ffmpeg"
  | "send_logs";

export interface JobState {
  running: boolean;
  tone: NoticeTone;
  message: string;
  detection?: TestDetectionResult;
}

const UNKNOWN_RESULT =
  "The cab did not answer in time, so the result is unknown. It may be installing an update. Check its status before you try again.";

/** Asks a cab to do something, and says how it went. */
export function useCabJob(api: ArcadeAPI) {
  const [job, setJob] = useState<JobState | null>(null);
  const isGone = useIsGone();

  const runJob = async (
    kind: Job,
    start: () => Promise<{ command: CommandStatus }>,
    timeoutMs: number,
    onDone?: () => void | Promise<void>,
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
      if (end.status === "done" && onDone) {
        await onDone();
      }
    } catch (err) {
      if (isGone()) return;
      const message = err instanceof Error ? err.message : "The cab could not do that.";
      next = { running: false, tone: "err", message };
    }
    setJob(next);
  };

  return { job, runJob };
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
    case "configure":
      return {
        running: false,
        tone: /restart OBS/i.test(command.status_detail ?? "") ? "warn" : "ok",
        message: command.status_detail || "OBS now uses the recommended settings.",
      };
    case "launch_obs":
      return {
        running: false,
        tone: "ok",
        message: command.status_detail || "OBS Studio launched and connected.",
      };
    case "restart_obs":
      return {
        running: false,
        tone: "ok",
        message: command.status_detail || "OBS Studio restarted and connected.",
      };
    case "install_ffmpeg":
      return {
        running: false,
        tone: "ok",
        message: command.status_detail || "FFmpeg is installed and ready.",
      };
    case "send_logs":
      return {
        running: false,
        tone: "ok",
        message: command.status_detail || "The cab sent its recent logs.",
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
