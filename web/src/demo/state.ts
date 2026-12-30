import type {
  ArcadeMode,
  ClipResult,
  DVRChunkItem,
  GameProfile,
  HLSGenerationItem,
  OBSState,
  PlayerAccess,
} from "../types";
import type { ClipPiece } from "./clips";

/** One recording in GET /demo/state. Tags are not yet matched to members. */
export interface DemoFeed {
  chunks: DVRChunkItem[];
  hls_generations: HLSGenerationItem[];
  hls_playlist_url: string;
  annotations: { start_time: string; end_time: string; side?: number; raw_tags: string[] }[];
  songs: DemoSong[];
}

export interface DemoSong {
  start_time: string;
  end_time: string;
  result_at?: string;
  outcome?: "failed" | "ended_early";
  title: string;
  /** Position in song_clips. */
  index: number;
  players: {
    raw_tag?: string;
    side?: number;
    chart?: string;
    score?: number;
    result?: "passed" | "failed";
    plate?: string;
  }[] | null;
}

export interface DemoSongClip {
  video_url: string;
  thumbnail_url: string;
  start_offset_ms: number;
  end_offset_ms: number;
  size_bytes: number;
}

/** GET /demo/state: what the server's demo recordings look like right now. */
export interface DemoFootage {
  now: string;
  rev: string;
  server_version: string;
  viewer_tag: string;
  game_type: string;
  supported_games: GameProfile[];
  feeds: Record<string, DemoFeed>;
  song_clips: (DemoSongClip | null)[];
  detection_url?: string;
}

export interface StoredProfile {
  sub: string;
  name: string;
  tags: Record<string, string>;
  linkedAt: Record<string, number>;
  access: PlayerAccess;
  requestedAt?: number;
  /** When the demo approves the request by itself. */
  approveAt?: number;
}

export interface StoredCab {
  id: string;
  name: string;
  /** Recording to show; cabs that the visitor adds have none and never come online. */
  feed?: string;
  gameType: string;
  source: string;
  autoSaveDisabled: boolean;
  lowBitratePreview: boolean;
  setupGameSkipped?: boolean;
  liveHours: number;
  clipDays: number;
  maxClips: number;
  splitMinutes: number;
  keepRecording: boolean;
  logUpload: boolean;
  /** When OBS has its recommended settings. Absent if it still needs them. */
  obsFixedAt?: number;
  obsState?: OBSState;
  obsRestartRequired?: boolean;
  ffmpegAvailable?: boolean;
  wingetAvailable?: boolean;
  createdAt: number;
  updatedAt: number;
  lastSplitAt?: number;
  offlineFrom?: number;
  offlineUntil?: number;
}

export interface StoredClip {
  id: string;
  sub: string;
  cabID: string;
  cabName: string;
  title: string;
  start: number;
  end: number;
  createdAt: number;
  expiresAt: number;
  /** Set for a clip that was cut in advance. */
  song?: number;
  /** Set for a clip that this browser puts together. */
  pieces?: ClipPiece[];
  autoSaved?: boolean;
  result?: ClipResult;
}

export interface StoredCommand {
  id: string;
  cabID: string;
  type:
    | "split_now"
    | "test_detection"
    | "restart"
    | "configure_obs"
    | "launch_obs"
    | "restart_obs"
    | "install_ffmpeg"
    | "send_logs";
  sub: string;
  createdAt: number;
}

export interface StoredInvite {
  code: string;
  label: string;
  createdAt: number;
}

/** Everything a visitor can change. */
export interface DemoStore {
  rev: string;
  name: string;
  timezone: string;
  titlePrefix: string;
  adminSubs: string[];
  profiles: StoredProfile[];
  cabs: StoredCab[];
  clips: StoredClip[];
  commands: StoredCommand[];
  invites: StoredInvite[];
  /** Songs that were auto-saved, so that a deleted clip does not come back. */
  autoSaved: string[];
  signedOut: Record<string, boolean>;
}

export const OWNER_SUB = "demo-owner";
export const PLAYER_SUB = "demo-player";

/** The settings of a new cab. The demo's footage is an hour long. */
export const CAB_DEFAULTS = {
  liveHours: 1,
  clipDays: 1,
  maxClips: 50,
  splitMinutes: 5,
  keepRecording: true,
  logUpload: false,
};

export const NO_ACCESS: PlayerAccess = {
  status: "none",
  auto_save: false,
  live_view: false,
  live_view_level: "none",
};

const DAY_MS = 24 * 60 * 60_000;

/** The admin page is seen as the arcade's owner, and every other page as one of its players. */
export function subForMode(mode: ArcadeMode): string {
  return mode === "admin" ? OWNER_SUB : PLAYER_SUB;
}

export function newStore(footage: DemoFootage, now: number, timezone: string): DemoStore {
  const joined = now - 30 * DAY_MS;
  const full: PlayerAccess = {
    status: "approved",
    auto_save: true,
    live_view: true,
    live_view_level: "full",
  };
  const profile = (
    sub: string,
    name: string,
    access: PlayerAccess,
    tag = "",
  ): StoredProfile => ({
    sub,
    name,
    tags: tag ? { [footage.game_type]: tag } : {},
    linkedAt: tag ? { [footage.game_type]: joined } : {},
    access,
    requestedAt: access.status === "pending" ? now - 12 * 60_000 : joined,
  });
  const cab = (n: string, autoSaveDisabled: boolean): StoredCab => ({
    id: `demo-cab-${n}`,
    name: `Demo Cab ${n}`,
    feed: n,
    gameType: footage.game_type,
    source: "Game Capture",
    autoSaveDisabled,
    lowBitratePreview: false,
    ...CAB_DEFAULTS,
    // The second cab has something to fix, to show how that works.
    ...(n === "2" ? {} : { obsFixedAt: joined }),
    obsState: "connected",
    ffmpegAvailable: true,
    wingetAvailable: true,
    createdAt: joined,
    updatedAt: joined,
  });
  return {
    rev: footage.rev,
    name: "Demo Arcade",
    timezone,
    titlePrefix: "Demo Clip",
    adminSubs: ["demo-coadmin"],
    profiles: [
      profile(OWNER_SUB, "Demo Owner", full),
      profile(PLAYER_SUB, "You", full, footage.viewer_tag),
      profile("demo-coadmin", "Sam (sample)", full),
      profile(
        "demo-member",
        "Riley (sample)",
        { ...full, live_view: false, live_view_level: "anonymized" },
        "SAMPLE#0001",
      ),
      profile("demo-request", "Alex (sample)", { ...NO_ACCESS, status: "pending" }),
    ],
    cabs: [
      cab("1", false),
      // Auto-save is off here, or every song would be saved once per cab.
      cab("2", true),
    ],
    clips: [],
    commands: [],
    invites: [],
    autoSaved: [],
    signedOut: {},
  };
}

export interface StoreStorage {
  load(): DemoStore | null;
  save(store: DemoStore): void;
  clear(): void;
}

const STORAGE_KEY = "stream_cab_demo_3";

/** Keeps the visitor's changes for this browser tab, across the demo's pages. */
export function tabStorage(): StoreStorage {
  let memory: DemoStore | null = null;
  return {
    load() {
      try {
        const raw = sessionStorage.getItem(STORAGE_KEY);
        return raw ? (JSON.parse(raw) as DemoStore) : memory;
      } catch {
        return memory;
      }
    },
    save(store) {
      memory = store;
      try {
        sessionStorage.setItem(STORAGE_KEY, JSON.stringify(store));
      } catch {
        // Storage is blocked: the changes last until the page closes.
      }
    },
    clear() {
      memory = null;
      try {
        sessionStorage.removeItem(STORAGE_KEY);
      } catch {
        // Nothing was stored.
      }
    },
  };
}
