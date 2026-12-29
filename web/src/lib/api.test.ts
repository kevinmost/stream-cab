import { afterEach, describe, expect, it, vi } from "vitest";
import { APIError, createArcadeAPI, setTransport } from "./api";

const defaultTransport = (path: string, init: RequestInit) => fetch(path, init);

afterEach(() => {
  setTransport(defaultTransport);
});

describe("createArcadeAPI.getTimelineIfChanged", () => {
  it("returns data and ETag on 200", async () => {
    const spy = vi.fn(async (_path: string, _init: RequestInit) =>
      new Response(JSON.stringify({ chunks: [], hls_generations: [], hls_playlist_url: "", annotations: [], songs: [] }), {
        status: 200,
        headers: { "Content-Type": "application/json", ETag: 'W/"abc123"' },
      }),
    );
    setTransport(spy);

    const api = createArcadeAPI("alpha");
    const res = await api.getTimelineIfChanged("cab-1");
    expect(res.modified).toBe(true);
    if (res.modified) {
      expect(res.etag).toBe('W/"abc123"');
      expect(res.data.chunks).toEqual([]);
    }
    expect(spy).toHaveBeenCalledWith(
      "/api/arcades/alpha/cabs/cab-1/dvr/timeline",
      expect.objectContaining({ credentials: "same-origin", headers: undefined }),
    );
  });

  it("sends If-None-Match and returns modified:false on 304", async () => {
    const spy = vi.fn(async () => new Response(null, { status: 304 }));
    setTransport(spy);

    const api = createArcadeAPI("alpha");
    const res = await api.getTimelineIfChanged("cab-1", 'W/"abc123"');
    expect(res).toEqual({ modified: false });
    expect(spy).toHaveBeenCalledWith(
      "/api/arcades/alpha/cabs/cab-1/dvr/timeline",
      expect.objectContaining({
        credentials: "same-origin",
        headers: { "If-None-Match": 'W/"abc123"' },
      }),
    );
  });

  it("throws APIError on non-OK response", async () => {
    setTransport(
      vi.fn(async () =>
        new Response(JSON.stringify({ error: "Forbidden" }), {
          status: 403,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );

    const api = createArcadeAPI("alpha");
    await expect(api.getTimelineIfChanged("cab-1", 'W/"abc123"')).rejects.toMatchObject({
      name: APIError.name,
      status: 403,
      message: "Forbidden",
    });
  });
});
