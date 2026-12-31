const RELOADED_AT_KEY = "stream_cab_reloaded_at";
const MIN_RELOAD_GAP_MS = 60_000;

/**
 * Parts of the page load when they are first needed. A page that was open during an update asks for
 * files that the server no longer has, and React would then show nothing at all. Reloading gets the
 * new version. The gap prevents endless reloads if the files are missing for another reason.
 */
export function reloadWhenCodeIsGone(): void {
  window.addEventListener("vite:preloadError", () => {
    try {
      const reloadedAt = Number(sessionStorage.getItem(RELOADED_AT_KEY));
      if (Date.now() - reloadedAt < MIN_RELOAD_GAP_MS) return;
      sessionStorage.setItem(RELOADED_AT_KEY, String(Date.now()));
    } catch {
      return;
    }
    window.location.reload();
  });
}
