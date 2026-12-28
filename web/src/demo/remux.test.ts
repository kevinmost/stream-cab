import { expect, it } from "vitest";
import { joinSegments } from "./clips";
import { Remuxer } from "./remux";
import fixture from "./testdata/segments.json";

// Three 1-second segments at 10 fps with sound, made by ffmpeg with the cab's HLS settings.
const bytes = (b64: string) => Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
const segments = fixture.segments.map(bytes);

function find(b: Uint8Array, type: string, from = 0): number {
  for (let i = from; i + 4 <= b.length; i++) {
    if ([...type].every((c, j) => b[i + j] === c.charCodeAt(0))) return i;
  }
  return -1;
}

it("joins segments of two recordings into one MP4", async () => {
  const urls: string[] = [];
  const { blob, durationSec } = await joinSegments(
    [
      { feed: "1", generation: "a", first: 1, count: 2 },
      { feed: "1", generation: "b", first: 0, count: 1 },
    ],
    async (url) => {
      urls.push(url);
      return url.includes("init-") ? bytes(fixture.init) : segments[Number(/(\d{6})\.m4s$/.exec(url)![1])];
    },
  );
  expect(urls).toEqual([
    "/demo/hls/1/files/init-a.mp4",
    "/demo/hls/1/files/seg-a-000001.m4s",
    "/demo/hls/1/files/seg-a-000002.m4s",
    "/demo/hls/1/files/init-b.mp4",
    "/demo/hls/1/files/seg-b-000000.m4s",
  ]);
  expect(durationSec).toBeCloseTo(3, 1);

  const mp4 = new Uint8Array(await blob.arrayBuffer());
  const dv = new DataView(mp4.buffer);
  const moov = find(mp4, "moov");
  const mdat = moov + dv.getUint32(moov - 4);
  expect(find(mp4, "mdat")).toBe(mdat);
  expect(find(mp4, "moof", mdat)).toBeGreaterThan(mdat); // The segments are embedded as they came.

  // Picture data must be where the index says: every sample is a run of length-prefixed units.
  const stsz = find(mp4, "stsz", find(mp4, "vide"));
  expect(dv.getUint32(stsz + 12)).toBe(30);
  const stco = find(mp4, "stco", stsz);
  expect(dv.getUint32(stco + 8)).toBe(3);
  for (let chunk = 0; chunk < 3; chunk++) {
    let at = dv.getUint32(stco + 12 + chunk * 4);
    const end = at + dv.getUint32(stsz + 16 + chunk * 40);
    while (at < end) at += 4 + dv.getUint32(at);
    expect(at).toBe(end);
  }
});

it("rejects damaged files", () => {
  const remuxer = new Remuxer();
  expect(() => remuxer.beginGeneration(segments[0])).toThrow();
  remuxer.beginGeneration(bytes(fixture.init));
  expect(() => remuxer.addSegment(segments[0].slice(0, 500))).toThrow();
  expect(() => remuxer.finish()).toThrow();
});
