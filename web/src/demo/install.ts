import { setTransport } from "../lib/api";
import type { HubPageConfig } from "../types";
import { DemoBackend } from "./backend";
import { createClipBuilder } from "./clips";
import { type DemoFootage, tabStorage } from "./state";

/** Set by the demo's sign-in button, which leads back to the demo instead of to Google. */
const SIGN_IN_PARAM = "demo_signin";

async function get(url: string): Promise<Response> {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
  return resp;
}

/** Makes the page talk to a pretend server in this browser. Returns a function that starts over. */
export function installDemo(cfg: HubPageConfig): () => void {
  const backend = new DemoBackend({
    slug: cfg.slug,
    mode: cfg.mode,
    baseURL: cfg.base_url,
    timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC",
    storage: tabStorage(),
    clips: createClipBuilder(),
    loadFootage: async () => (await (await get("/demo/state")).json()) as DemoFootage,
    loadDetection: async (url) => (await get(url)).text(),
  });
  const params = new URLSearchParams(window.location.search);
  if (params.has(SIGN_IN_PARAM)) {
    backend.signIn();
    window.history.replaceState({}, "", window.location.pathname);
  }
  setTransport((path, init) => backend.fetch(path, init));
  return () => {
    backend.reset();
    window.location.reload();
  };
}
