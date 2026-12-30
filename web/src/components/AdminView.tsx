import { useCallback, useEffect, useRef, useState } from "react";
import type { ArcadeAPI } from "../lib/api";
import { scrollBehavior, trimTrailingSlash } from "../lib/hub";
import { drives, formatGB, formatHours } from "../lib/storage";
import type { AdminOverviewResponse } from "../types";
import { CabsSection } from "./admin/CabsSection";
import { cabPanelID, type CabTab } from "./admin/CabTabs";
import { DangerZone } from "./admin/DangerZone";
import { PlayersSection } from "./admin/PlayersSection";
import { SettingsCard } from "./admin/SettingsCard";
import { type Act, plainButton, useIsGone } from "./admin/ui";
import { LowSpaceBanner } from "./LowSpaceBanner";


const POLL_INTERVAL_MS = 5_000;

export interface AdminViewProps {
  api: ArcadeAPI;
  baseUrl: string;
  onArcadeUpdated: (name: string) => void;
  /** Something changed that the rest of the page may show too. */
  onChanged: () => Promise<void>;
}

export function AdminView({ api, baseUrl, onArcadeUpdated, onChanged }: AdminViewProps) {
  const [data, setData] = useState<AdminOverviewResponse | null>(null);
  const [loadError, setLoadError] = useState("");
  const [actionError, setActionError] = useState("");
  const [openCabID, setOpenCabID] = useState("");
  const [cabTab, setCabTab] = useState<CabTab>("setup");
  const isGone = useIsGone();
  // Goes up with every load and change, so that an older reply never replaces newer data.
  const seqRef = useRef(0);

  const load = useCallback(async () => {
    const seq = ++seqRef.current;
    try {
      const next = await api.getAdminOverview();
      if (seq !== seqRef.current) return;
      setData(next);
      setLoadError("");
      onArcadeUpdated(next.arcade.name);
    } catch (err) {
      if (seq !== seqRef.current) return;
      setLoadError(err instanceof Error ? err.message : "Could not load this page.");
    }
  }, [api, onArcadeUpdated]);

  useEffect(() => {
    void load();
    const refresh = () => {
      if (document.visibilityState === "visible") void load();
    };
    const timer = window.setInterval(refresh, POLL_INTERVAL_MS);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [load]);

  const act: Act = async (change) => {
    setActionError("");
    seqRef.current++;
    try {
      await change();
    } catch (err) {
      if (!isGone()) setActionError(err instanceof Error ? err.message : "That did not work.");
      return false;
    }
    await Promise.all([load(), onChanged()]);
    return true;
  };

  if (!data) {
    return (
      <div className="space-y-4 rounded-lg border border-border bg-surface p-8 text-center text-sm text-muted">
        <p>{loadError || "Loading…"}</p>
        {loadError ? (
          <button type="button" onClick={() => void load()} className={plainButton}>
            Try again
          </button>
        ) : null}
      </div>
    );
  }

  const showStorage = (cabID: string) => {
    setOpenCabID(cabID);
    setCabTab("storage");
    // The section only exists once its card has opened.
    window.setTimeout(() => {
      document.getElementById(cabPanelID(cabID, "storage"))?.scrollIntoView({ behavior: scrollBehavior() });
    });
  };

  const publicURL = trimTrailingSlash(data.public_url || baseUrl || window.location.origin);
  return (
    <div className="space-y-8">
      {loadError ? (
        <p
          role="status"
          className="rounded-md border border-warn/35 bg-warn/10 px-3.5 py-2.5 text-xs text-warn-ink"
        >
          This page may be out of date: {loadError}
        </p>
      ) : null}
      {data.cabs
        .filter((cab) => cab.low_space)
        .map((cab) => (
          <LowSpaceBanner key={cab.id} cabName={cab.name} autoSavePaused={cab.auto_save_paused}>
            {cab.storage ? (
              <p>
                {drives(cab.storage)
                  .map((d) => `${d.label}: ${formatGB(d.free)} free`)
                  .join(" · ")}
                . Live view keeps {formatHours(cab.storage.live_hours)} of the{" "}
                {formatHours(cab.live_retention_hours)} you set.
              </p>
            ) : null}
            <button type="button" onClick={() => showStorage(cab.id)} className={plainButton}>
              Open storage settings
            </button>
          </LowSpaceBanner>
        ))}
      <PlayersSection
        api={api}
        players={data.players}
        games={data.supported_games}
        unlinkedTags={data.recent_unmapped_tags}
        isOwner={data.is_arcade_owner}
        act={act}
      />
      <CabsSection
        api={api}
        cabs={data.cabs}
        games={data.supported_games}
        daemonVersion={data.desired_daemon_version}
        publicURL={publicURL}
        act={act}
        onRefresh={load}
        openCabID={openCabID}
        onOpenCab={setOpenCabID}
        tab={cabTab}
        onTab={setCabTab}
      />
      <SettingsCard
        api={api}
        arcade={data.arcade}
        invites={data.coadmin_invites}
        isOwner={data.is_arcade_owner}
        publicURL={publicURL}
        act={act}
      />

      <DangerZone
        api={api}
        arcade={data.arcade}
        cabs={data.cabs}
        isOwner={data.is_arcade_owner}
        act={act}
      />

      {/* Fixed, because the button that failed can be far from the top of the page. */}
      {actionError ? (
        <div
          role="alert"
          className="fixed inset-x-4 bottom-[max(1rem,env(safe-area-inset-bottom))] z-40 mx-auto flex max-w-lg items-center justify-between gap-3 rounded-lg border border-danger/45 bg-surface px-4 py-2 text-sm text-danger-ink shadow-float"
        >
          <span>{actionError}</span>
          <button
            type="button"
            onClick={() => setActionError("")}
            className="min-h-11 shrink-0 text-sm font-medium text-muted hover:text-ink"
          >
            Dismiss
          </button>
        </div>
      ) : null}
    </div>
  );
}
