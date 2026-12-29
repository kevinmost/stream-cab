import { describe, expect, it } from "vitest";
import type { AdminCabSummary } from "../../types";
import { computeSetupSteps, installOneLiner } from "./CabSetupChecklist";

function baseCab(overrides: Partial<AdminCabSummary> = {}): AdminCabSummary {
  return {
    id: "cab-1",
    name: "Cab 1",
    online: true,
    obs_connected: true,
    recording_active: true,
    split_supported: true,
    dvr_chunk_count: 1,
    dvr_retention_hours: 6,
    dvr_span_sec: 300,
    last_seen_at: "2026-12-29T00:00:00Z",
    clip_retention_days: 1,
    max_clips_per_user: 50,
    low_space: false,
    auto_save_paused: false,
    controllable: true,
    diagnostics_reported: true,
    obs_state: "connected",
    obs_running: true,
    obs_restart_required: false,
    ffmpeg_available: true,
    winget_available: true,
    live_retention_hours: 6,
    split_minutes: 5,
    keep_recording: true,
    obs_changes: [],
    log_upload: false,
    logs_supported: true,
    game_type: "piu_phoenix_2",
    obs_capture_source: "Game Capture",
    ...overrides,
  };
}

describe("computeSetupSteps", () => {
  it("marks all 5 steps done when healthy", () => {
    const steps = computeSetupSteps(baseCab());
    expect(steps).toHaveLength(5);
    expect(steps.every((s) => s.done)).toBe(true);
  });

  it("completes step 5 when skipped for DVR only", () => {
    const steps = computeSetupSteps(
      baseCab({ game_type: "", obs_capture_source: "", setup_game_skipped: true }),
    );
    expect(steps.find((s) => s.id === "game")?.done).toBe(true);
    expect(steps.every((s) => s.done)).toBe(true);
  });

  it("regresses when OBS disconnects or restart is required", () => {
    const dropped = computeSetupSteps(baseCab({ obs_connected: false, obs_state: "not_running" }));
    expect(dropped.find((s) => s.id === "obs")?.done).toBe(false);
    expect(dropped.find((s) => s.id === "dvr")?.done).toBe(false);

    const needsRestart = computeSetupSteps(baseCab({ obs_restart_required: true }));
    expect(needsRestart.find((s) => s.id === "obs")?.done).toBe(true);
    expect(needsRestart.find((s) => s.id === "dvr")?.done).toBe(false);
  });

  it("treats FFmpeg as ready when older daemon does not report diagnostics", () => {
    const steps = computeSetupSteps(
      baseCab({ diagnostics_reported: false, ffmpeg_available: false }),
    );
    expect(steps.find((s) => s.id === "ffmpeg")?.done).toBe(true);
  });

  it("flags missing FFmpeg when diagnostics are reported", () => {
    const steps = computeSetupSteps(
      baseCab({ diagnostics_reported: true, ffmpeg_available: false }),
    );
    expect(steps.find((s) => s.id === "ffmpeg")?.done).toBe(false);
  });
});

describe("installOneLiner", () => {
  it("bakes in the server URL and pins release tags", () => {
    const cmd = installOneLiner("https://stream.cab", "kevinmost/stream-cab", "v0.6.52");
    expect(cmd).toContain("$env:STREAM_CAB_SERVER_URL = 'https://stream.cab'");
    expect(cmd).toContain("/kevinmost/stream-cab/v0.6.52/scripts/install-daemon.ps1");
  });
});
