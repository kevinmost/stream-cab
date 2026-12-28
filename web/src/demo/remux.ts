// Joins fragmented-MP4 HLS segments into one ordinary MP4 without re-encoding, which is what the
// cab does with ffmpeg. A plain MP4 has its index at the front, so every player can seek in it.

export interface RemuxGeneration {
  init: Uint8Array;
  /** Consecutive media segments. */
  segments: Uint8Array[];
}

interface Sample {
  /** Position in the segment's bytes. */
  offset: number;
  size: number;
  duration: number;
  /** Composition offset. */
  cto: number;
  sync: boolean;
}

interface InitTrack {
  id: number;
  handler: string;
  timescale: number;
  mediaTime: number;
  stsd: Uint8Array;
  tkhd: Uint8Array;
  hdlr: Uint8Array;
  mediaHeader: Uint8Array;
  dinf: Uint8Array;
  language: number;
  defaultDuration: number;
  defaultSize: number;
  defaultFlags: number;
}

interface OutTrack {
  init: InitTrack;
  /** Decode time, which may be negative until the track is written. */
  dts: number[];
  cto: number[];
  sizes: number[];
  sync: boolean[];
  /** End of the last sample. */
  end: number;
  chunks: { offset: number; samples: number; description: number }[];
  descriptions: Uint8Array[];
}

const text = (b: Uint8Array, at: number) => String.fromCharCode(b[at], b[at + 1], b[at + 2], b[at + 3]);
const view = (b: Uint8Array) => new DataView(b.buffer, b.byteOffset, b.byteLength);
const u32 = (b: Uint8Array, at: number) => view(b).getUint32(at);
const u64 = (b: Uint8Array, at: number) => Number(view(b).getBigUint64(at));

interface Box {
  type: string;
  start: number;
  /** Start of the content. */
  body: number;
  end: number;
}

function boxes(b: Uint8Array, start = 0, end = b.length): Box[] {
  const out: Box[] = [];
  for (let at = start; at + 8 <= end; ) {
    let size = u32(b, at);
    let header = 8;
    if (size === 1) {
      size = u64(b, at + 8);
      header = 16;
    } else if (size === 0) {
      size = end - at;
    }
    if (size < header || at + size > end) throw new Error("damaged MP4 box");
    out.push({ type: text(b, at + 4), start: at, body: at + header, end: at + size });
    at += size;
  }
  return out;
}

function child(b: Uint8Array, parent: Box, ...path: string[]): Box | undefined {
  let box: Box | undefined = parent;
  for (const type of path) {
    if (!box) return undefined;
    box = boxes(b, box.body, box.end).find((x) => x.type === type);
  }
  return box;
}

function need<T>(value: T | undefined, what: string): T {
  if (value === undefined) throw new Error(`MP4 has no ${what}`);
  return value;
}

function parseInit(b: Uint8Array): InitTrack[] {
  const moov = need(boxes(b).find((x) => x.type === "moov"), "moov");
  const inner = boxes(b, moov.body, moov.end);
  const mvex = inner.find((x) => x.type === "mvex");
  const trex = mvex ? boxes(b, mvex.body, mvex.end).filter((x) => x.type === "trex") : [];
  const tracks: InitTrack[] = [];
  for (const trak of inner.filter((x) => x.type === "trak")) {
    const tkhd = need(child(b, trak, "tkhd"), "tkhd");
    const mdhd = need(child(b, trak, "mdia", "mdhd"), "mdhd");
    const hdlr = need(child(b, trak, "mdia", "hdlr"), "hdlr");
    const minf = need(child(b, trak, "mdia", "minf"), "minf");
    const stsd = need(child(b, minf, "stbl", "stsd"), "stsd");
    const handler = text(b, hdlr.body + 8);
    if (handler !== "vide" && handler !== "soun") continue;
    const id = u32(b, tkhd.body + (b[tkhd.body] === 1 ? 20 : 12));
    const longTimes = b[mdhd.body] === 1;

    let mediaTime = 0;
    const elst = child(b, trak, "edts", "elst");
    if (elst) {
      const long = b[elst.body] === 1;
      for (let i = 0, at = elst.body + 8; i < u32(b, elst.body + 4); i++, at += long ? 20 : 12) {
        const t = long ? Number(view(b).getBigInt64(at + 8)) : view(b).getInt32(at + 4);
        if (t >= 0) {
          mediaTime = t;
          break;
        }
      }
    }
    const defaults = trex.find((x) => u32(b, x.body + 4) === id);
    tracks.push({
      id,
      handler,
      timescale: u32(b, mdhd.body + (longTimes ? 20 : 12)),
      language: view(b).getUint16(mdhd.body + (longTimes ? 32 : 20)),
      mediaTime,
      stsd: b.slice(stsd.start, stsd.end),
      tkhd: b.slice(tkhd.start, tkhd.end),
      hdlr: b.slice(hdlr.start, hdlr.end),
      mediaHeader: (() => {
        const box = need(child(b, minf, handler === "vide" ? "vmhd" : "smhd"), "media header");
        return b.slice(box.start, box.end);
      })(),
      dinf: (() => {
        const box = need(child(b, minf, "dinf"), "dinf");
        return b.slice(box.start, box.end);
      })(),
      defaultDuration: defaults ? u32(b, defaults.body + 12) : 0,
      defaultSize: defaults ? u32(b, defaults.body + 16) : 0,
      defaultFlags: defaults ? u32(b, defaults.body + 20) : 0,
    });
  }
  return tracks;
}

interface Run {
  trackID: number;
  baseTime: number;
  samples: Sample[];
}

function parseSegment(b: Uint8Array, tracks: InitTrack[]): Run[] {
  const runs: Run[] = [];
  const dv = view(b);
  for (const moof of boxes(b).filter((x) => x.type === "moof")) {
    let previousEnd = moof.start;
    for (const traf of boxes(b, moof.body, moof.end).filter((x) => x.type === "traf")) {
      const inner = boxes(b, traf.body, traf.end);
      const tfhd = need(inner.find((x) => x.type === "tfhd"), "tfhd");
      const flags = u32(b, tfhd.body) & 0xffffff;
      const id = u32(b, tfhd.body + 4);
      const track = tracks.find((t) => t.id === id);
      let at = tfhd.body + 8;
      let base = flags & 0x20000 ? moof.start : previousEnd;
      if (flags & 0x1) {
        base = u64(b, at);
        at += 8;
      }
      if (flags & 0x2) at += 4;
      const take = (flag: number, fallback: number) => {
        if (!(flags & flag)) return fallback;
        at += 4;
        return u32(b, at - 4);
      };
      const duration = take(0x8, track?.defaultDuration ?? 0);
      const size = take(0x10, track?.defaultSize ?? 0);
      const sampleFlags = take(0x20, track?.defaultFlags ?? 0);
      const tfdt = need(inner.find((x) => x.type === "tfdt"), "tfdt");
      const samples: Sample[] = [];
      let offset = base;
      for (const trun of inner.filter((x) => x.type === "trun")) {
        const tf = u32(b, trun.body);
        const signed = tf >>> 24 !== 0;
        const count = u32(b, trun.body + 4);
        let p = trun.body + 8;
        if (tf & 0x1) {
          offset = base + dv.getInt32(p);
          p += 4;
        }
        let firstFlags: number | undefined;
        if (tf & 0x4) {
          firstFlags = u32(b, p);
          p += 4;
        }
        const next = (flag: number, fallback: number) => {
          if (!(tf & flag)) return fallback;
          p += 4;
          return u32(b, p - 4);
        };
        for (let i = 0; i < count; i++) {
          const d = next(0x100, duration);
          const s = next(0x200, size);
          const f = next(0x400, i === 0 && firstFlags !== undefined ? firstFlags : sampleFlags);
          const c = next(0x800, 0);
          if (offset + s > b.length) throw new Error("MP4 sample is outside its segment");
          // Bit 16 is sample_is_non_sync_sample.
          samples.push({ offset, size: s, duration: d, cto: signed ? c | 0 : c, sync: !(f & 0x10000) });
          offset += s;
        }
      }
      previousEnd = offset;
      if (track && samples.length > 0) {
        runs.push({
          trackID: id,
          baseTime: b[tfdt.body] === 1 ? u64(b, tfdt.body + 4) : u32(b, tfdt.body + 4),
          samples,
        });
      }
    }
  }
  return runs;
}

function sameBytes(a: Uint8Array, b: Uint8Array): boolean {
  return a.length === b.length && a.every((x, i) => x === b[i]);
}

function concat(parts: Uint8Array[]): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let at = 0;
  for (const p of parts) {
    out.set(p, at);
    at += p.length;
  }
  return out;
}

/** Takes an array because browsers limit how many arguments a call can have. */
function wordList(values: number[]): Uint8Array {
  const out = new Uint8Array(values.length * 4);
  const dv = view(out);
  values.forEach((v, i) => dv.setUint32(i * 4, v >>> 0));
  return out;
}

function box(type: string, ...parts: Uint8Array[]): Uint8Array<ArrayBuffer> {
  const name = Uint8Array.from(type, (c) => c.charCodeAt(0));
  const size = parts.reduce((n, p) => n + p.length, 8);
  return concat([words(size), name, ...parts]);
}

function words(...values: number[]): Uint8Array {
  return wordList(values);
}

/** Run-length encodes values as [count, value] pairs. */
function runLengths(values: number[]): number[] {
  const out: number[] = [];
  for (const v of values) {
    if (out.length > 0 && out[out.length - 1] === v) out[out.length - 2]++;
    else out.push(1, v);
  }
  return out;
}

const MOVIE_TIMESCALE = 1000;

function writeTrack(t: OutTrack, id: number, dataStart: number): { trak: Uint8Array; duration: number } {
  const { init } = t;
  // Start decoding at zero; the edit list then hides anything that lies before the clip.
  const shift = Math.max(0, -t.dts[0]);
  const lead = Math.max(0, t.dts[0]);
  const deltas = t.dts.map((d, i) => (i + 1 < t.dts.length ? t.dts[i + 1] : t.end) - d);
  const mediaDuration = t.end - t.dts[0];
  const toMovie = (n: number) => Math.round((n * MOVIE_TIMESCALE) / init.timescale);
  const lastShown = t.dts.reduce((max, d, i) => Math.max(max, d + t.cto[i] + deltas[i]), 0);
  const shown = toMovie(lastShown - lead);
  const duration = toMovie(lead) + shown;

  const edits = lead > 0 ? [[toMovie(lead), -1], [shown, 0]] : [[shown, shift]];
  const elst = box("elst", words(0, edits.length, ...edits.flatMap(([d, at]) => [d, at, 0x10000])));

  const tkhd = init.tkhd.slice();
  const tk = view(tkhd);
  if (tkhd[8] === 1) {
    tk.setUint32(28, id);
    tk.setBigUint64(36, BigInt(duration));
  } else {
    tk.setUint32(20, id);
    tk.setUint32(28, duration);
  }

  const cto = runLengths(t.cto);
  const stsc: number[] = [];
  t.chunks.forEach((c, i) => {
    const n = stsc.length;
    if (n === 0 || stsc[n - 2] !== c.samples || stsc[n - 1] !== c.description) {
      stsc.push(i + 1, c.samples, c.description);
    }
  });
  const stts = runLengths(deltas);
  const syncs = t.sync.flatMap((s, i) => (s ? [i + 1] : []));
  const stbl = box(
    "stbl",
    box("stsd", words(0, t.descriptions.length), ...t.descriptions),
    box("stts", words(0, stts.length / 2), wordList(stts)),
    ...(t.cto.some((c) => c !== 0)
      ? [box("ctts", words(t.cto.some((c) => c < 0) ? 0x1000000 : 0, cto.length / 2), wordList(cto))]
      : []),
    ...(syncs.length < t.sync.length ? [box("stss", words(0, syncs.length), wordList(syncs))] : []),
    box("stsc", words(0, stsc.length / 3), wordList(stsc)),
    box("stsz", words(0, 0, t.sizes.length), wordList(t.sizes)),
    box("stco", words(0, t.chunks.length), wordList(t.chunks.map((c) => dataStart + c.offset))),
  );
  const mdhd = box("mdhd", words(0, 0, 0, init.timescale, mediaDuration, init.language << 16));
  const minf = box("minf", init.mediaHeader, init.dinf, stbl);
  return {
    trak: box("trak", tkhd, box("edts", elst), box("mdia", mdhd, init.hdlr, minf)),
    duration,
  };
}

/** Collects segments one at a time, so that a long clip is never in memory twice. */
export class Remuxer {
  private tracks: OutTrack[] = [];
  private data: Blob[] = [];
  private dataSize = 0;
  private current: InitTrack[] = [];
  /** Where the current generation starts in the clip, in seconds. */
  private origin = 0;
  /** Presentation time of the current generation's first picture, in seconds. */
  private start: number | null = null;

  /** Call before the first segment of every generation. */
  beginGeneration(init: Uint8Array): void {
    this.current = parseInit(init);
    if (this.current.length === 0) throw new Error("MP4 has no tracks");
    this.origin = this.seconds();
    this.start = null;
    if (this.tracks.length === 0) {
      this.tracks = this.current.map((t) => ({
        init: t,
        dts: [],
        cto: [],
        sizes: [],
        sync: [],
        end: 0,
        chunks: [],
        descriptions: [],
      }));
    }
  }

  private seconds(): number {
    const main = this.tracks.find((t) => t.init.handler === "vide") ?? this.tracks[0];
    if (!main || main.dts.length === 0) return 0;
    return (main.end - main.dts[0]) / main.init.timescale;
  }

  addSegment(bytes: Uint8Array): void {
    const runs = parseSegment(bytes, this.current);
    if (this.start === null) {
      const main = this.current.find((t) => t.handler === "vide") ?? this.current[0];
      const run = need(runs.find((r) => r.trackID === main.id), "samples for its main track");
      let dts = run.baseTime;
      let first = Infinity;
      for (const s of run.samples) {
        first = Math.min(first, dts + s.cto);
        dts += s.duration;
      }
      this.start = (first - main.mediaTime) / main.timescale;
    }
    for (const run of runs) {
      const track = need(this.current.find((t) => t.id === run.trackID), "track");
      const out = this.tracks.find((t) => t.init.handler === track.handler);
      if (out) this.addRun(out, track, run);
    }
    this.data.push(new Blob([bytes as Uint8Array<ArrayBuffer>]));
    this.dataSize += bytes.length;
  }

  private addRun(out: OutTrack, track: InitTrack, run: Run): void {
    const stsdHeader = 16;
    const entry = track.stsd.slice(stsdHeader);
    let description = out.descriptions.findIndex((d) => sameBytes(d, entry)) + 1;
    if (description === 0) description = out.descriptions.push(entry);

    const scale = out.init.timescale / track.timescale;
    const shift = this.origin - this.start!;
    let time = run.baseTime - track.mediaTime;
    let chunk: OutTrack["chunks"][number] | null = null;
    for (const s of run.samples) {
      const dts = Math.round((time / track.timescale + shift) * out.init.timescale);
      time += s.duration;
      const duration = Math.max(1, Math.round(s.duration * scale));
      const last = out.dts[out.dts.length - 1];
      if (track.handler === "soun") {
        // Sound that belongs before the clip, or that repeats what the last recording ended with.
        const before = out.dts.length === 0 && dts + duration <= 0;
        if (before || (out.dts.length > 0 && dts < out.end - duration / 2)) {
          if (chunk) throw new Error("MP4 sound is out of order");
          continue;
        }
      }
      if (!chunk) {
        chunk = { offset: this.dataSize + s.offset, samples: 0, description };
        out.chunks.push(chunk);
      }
      const at = last === undefined ? dts : Math.max(dts, last + 1);
      out.dts.push(at);
      out.cto.push(Math.round(s.cto * scale));
      out.sizes.push(s.size);
      out.sync.push(s.sync);
      out.end = at + duration;
      chunk.samples++;
    }
  }

  finish(): { blob: Blob; durationSec: number } {
    const tracks = this.tracks.filter((t) => t.dts.length > 0);
    if (tracks.length === 0) throw new Error("the clip is empty");
    if (this.dataSize > 0xf000_0000) throw new Error("the clip is too large");
    const ftyp = box("ftyp", Uint8Array.from("isom\0\0\x02\0isomiso2avc1mp41", (c) => c.charCodeAt(0)));
    const build = (dataStart: number) => {
      const written = tracks.map((t, i) => writeTrack(t, i + 1, dataStart));
      const duration = Math.max(...written.map((w) => w.duration));
      const mvhd = box(
        "mvhd",
        words(0, 0, 0, MOVIE_TIMESCALE, duration, 0x10000, 0x1000000, 0, 0),
        words(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000),
        words(0, 0, 0, 0, 0, 0, tracks.length + 1),
      );
      return { moov: box("moov", mvhd, ...written.map((w) => w.trak)), duration };
    };
    // The index holds file offsets, which depend on its own size but do not change it.
    const { moov, duration } = build(ftyp.length + build(0).moov.length + 8);
    const mdat = concat([words(this.dataSize + 8), Uint8Array.from("mdat", (c) => c.charCodeAt(0))]);
    return {
      blob: new Blob([ftyp, moov, mdat, ...this.data], { type: "video/mp4" }),
      durationSec: duration / MOVIE_TIMESCALE,
    };
  }
}
