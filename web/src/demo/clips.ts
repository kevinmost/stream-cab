import { Remuxer } from "./remux";

/** Consecutive segments of one recording. */
export interface ClipPiece {
  feed: string;
  generation: string;
  first: number;
  count: number;
}

export interface BuiltClip {
  video_url: string;
  thumbnail_url?: string;
  size_bytes: number;
}

export interface ClipBuilder {
  /** Returns the finished clip, or null while it is still being built. Throws if it cannot be built. */
  get(clipID: string, pieces: ClipPiece[]): BuiltClip | null;
  forget(clipID: string): void;
}

const THUMBNAIL_WIDTH = 640;
const THUMBNAIL_BEFORE_END_SEC = 6;
const THUMBNAIL_TIMEOUT_MS = 8_000;

async function download(url: string): Promise<Uint8Array> {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
  return new Uint8Array(await resp.arrayBuffer());
}

export async function joinSegments(
  pieces: ClipPiece[],
  load: (url: string) => Promise<Uint8Array> = download,
): Promise<{ blob: Blob; durationSec: number }> {
  const remuxer = new Remuxer();
  for (const p of pieces) {
    const base = `/demo/hls/${p.feed}/files`;
    remuxer.beginGeneration(await load(`${base}/init-${p.generation}.mp4`));
    for (let seq = p.first; seq < p.first + p.count; seq++) {
      remuxer.addSegment(await load(`${base}/seg-${p.generation}-${String(seq).padStart(6, "0")}.m4s`));
    }
  }
  return remuxer.finish();
}

/** Grabs a picture near the end, where the results screen is. Must be a data URL: the CSP blocks blob images. */
async function makeThumbnail(url: string, durationSec: number): Promise<string | undefined> {
  const video = document.createElement("video");
  video.muted = true;
  video.playsInline = true;
  video.preload = "auto";
  try {
    return await new Promise<string | undefined>((resolve, reject) => {
      const timer = window.setTimeout(() => resolve(undefined), THUMBNAIL_TIMEOUT_MS);
      video.onerror = () => {
        window.clearTimeout(timer);
        reject(new Error("this browser cannot play the clip"));
      };
      video.onloadeddata = () => {
        video.currentTime =
          durationSec > THUMBNAIL_BEFORE_END_SEC
            ? durationSec - THUMBNAIL_BEFORE_END_SEC
            : durationSec / 2;
      };
      video.onseeked = () => {
        window.clearTimeout(timer);
        const canvas = document.createElement("canvas");
        canvas.width = THUMBNAIL_WIDTH;
        canvas.height = Math.round((THUMBNAIL_WIDTH * video.videoHeight) / (video.videoWidth || 1));
        canvas.getContext("2d")?.drawImage(video, 0, 0, canvas.width, canvas.height);
        resolve(canvas.toDataURL("image/jpeg", 0.8));
      };
      video.src = url;
      video.load();
    });
  } finally {
    video.onerror = null;
    video.removeAttribute("src");
    video.load();
  }
}

/** Builds clips in this page. They are lost when the page closes and rebuilt when it is next opened. */
export function createClipBuilder(): ClipBuilder {
  const clips = new Map<string, { built?: BuiltClip; error?: unknown }>();

  async function build(clipID: string, pieces: ClipPiece[]) {
    const entry = clips.get(clipID);
    try {
      const { blob, durationSec } = await joinSegments(pieces);
      const url = URL.createObjectURL(blob);
      try {
        const built = {
          video_url: url,
          thumbnail_url: await makeThumbnail(url, durationSec),
          size_bytes: blob.size,
        };
        if (clips.get(clipID) !== entry || !entry) throw new Error("the clip was deleted");
        entry.built = built;
      } catch (err) {
        URL.revokeObjectURL(url);
        throw err;
      }
    } catch (err) {
      if (entry) entry.error = err;
    }
  }

  return {
    get(clipID, pieces) {
      let entry = clips.get(clipID);
      if (!entry) {
        entry = {};
        clips.set(clipID, entry);
        void build(clipID, pieces);
      }
      if (entry.error) throw entry.error;
      return entry.built ?? null;
    },
    forget(clipID) {
      const url = clips.get(clipID)?.built?.video_url;
      if (url) URL.revokeObjectURL(url);
      clips.delete(clipID);
    },
  };
}
