import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import { arcadeLoginURL } from "../lib/hub";
import type { CabView, ClipItem, JobItem } from "../types";
import { CabAccessGate, cabOptionSuffix, isCabApproved } from "./CabAccessGate";
import { ClipCard } from "./ClipCard";
import { LiveView } from "./LiveView";

export interface PlayerViewProps {
  api: ArcadeAPI;
  slug: string;
  timezone: string;
  arcadeDisplayName?: string;
  cabs: CabView[];
  clips: ClipItem[];
  jobs: JobItem[];
  youtubeConnected: boolean;
  needsReconnect?: boolean;
  gameTags?: Record<string, string>;
  youtubeDisabledHint?: string;
  retryingJobIDs: Set<string>;
  onRetryJob: (jobID: string) => void;
  onClipsUpdated: (updater: ClipItem[] | ((prev: ClipItem[]) => ClipItem[])) => void;
  onJobsUpdated: (updater: JobItem[] | ((prev: JobItem[]) => JobItem[])) => void;
  onCabsUpdated: (updater: (prev: CabView[]) => CabView[]) => void;
  onNeedsReconnect: () => void;
  onRefreshMe: () => Promise<void>;
  onAlert: (msg: string) => void;
}

function upsertByID<T extends { id: string }>(list: T[], next: T): T[] {
  const idx = list.findIndex((item) => item.id === next.id);
  if (idx === -1) return [next, ...list];
  const copy = list.slice();
  copy[idx] = next;
  return copy;
}

const CLIPS_PAGE_SIZE = 10;

export function PlayerView({
  api,
  slug,
  timezone,
  arcadeDisplayName = "",
  cabs,
  clips,
  jobs,
  youtubeConnected,
  needsReconnect = false,
  gameTags,
  youtubeDisabledHint,
  retryingJobIDs,
  onRetryJob,
  onClipsUpdated,
  onJobsUpdated,
  onCabsUpdated,
  onNeedsReconnect,
  onRefreshMe,
  onAlert,
}: PlayerViewProps) {
  const [activeClipID, setActiveClipID] = useState<string | null>(null);
  const [visibleClipCount, setVisibleClipCount] = useState(CLIPS_PAGE_SIZE);
  const [uploadingClipIDs, setUploadingClipIDs] = useState<Set<string>>(() => new Set());
  const [deletingClipIDs, setDeletingClipIDs] = useState<Set<string>>(() => new Set());
  const [gateCabID, setGateCabID] = useState<string>(() => cabs[0]?.id || "");

  const mountedRef = useRef(true);
  const clipsSectionRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (cabs.length === 0) {
      setGateCabID("");
    } else if (!cabs.some((c) => c.id === gateCabID)) {
      setGateCabID(cabs[0].id);
    }
  }, [cabs, gateCabID]);

  // Drop activeClipID only if that clip is gone or no longer ready.
  useEffect(() => {
    if (!activeClipID) return;
    const match = clips.find((c) => c.id === activeClipID);
    if (!match || match.status !== "ready" || !match.video_url) {
      setActiveClipID(null);
    }
  }, [activeClipID, clips]);

  const approvedCabs = useMemo(() => cabs.filter(isCabApproved), [cabs]);
  const hasApprovedCab = approvedCabs.length > 0;
  const gateCab = useMemo(
    () => cabs.find((c) => c.id === gateCabID) || cabs[0] || null,
    [cabs, gateCabID],
  );

  const hasLinkedTag = useMemo(
    () => Object.values(gameTags || {}).some((tag) => Boolean(tag?.trim())),
    [gameTags],
  );
  const autoClipsAvailable = useMemo(
    () => approvedCabs.some((c) => Boolean(c.game_type?.trim()) && !c.auto_save_disabled),
    [approvedCabs],
  );

  const sortedClips = useMemo(
    () =>
      clips
        .slice()
        .sort(
          (a, b) =>
            new Date(b.created_at).getTime() - new Date(a.created_at).getTime() ||
            // Songs auto-saved in one batch share created_at.
            new Date(b.start_time).getTime() - new Date(a.start_time).getTime(),
        ),
    [clips],
  );

  // Keep the playing clip mounted when newer clips push it past the visible count.
  const activeClipIndex = sortedClips.findIndex((c) => c.id === activeClipID);
  const visibleClips = sortedClips.slice(0, Math.max(visibleClipCount, activeClipIndex + 1));
  const hiddenClipCount = sortedClips.length - visibleClips.length;

  const latestJobByClipID = useMemo(() => {
    const map = new Map<string, JobItem>();
    for (const job of jobs) {
      if (!job.clip_id) continue;
      const existing = map.get(job.clip_id);
      if (
        !existing ||
        new Date(job.created_at).getTime() > new Date(existing.created_at).getTime()
      ) {
        map.set(job.clip_id, job);
      }
    }
    return map;
  }, [jobs]);

  const connectHref = useMemo(
    () =>
      arcadeLoginURL(
        slug,
        window.location.pathname || `/a/${encodeURIComponent(slug)}`,
        "youtube",
      ),
    [slug],
  );

  const handleJoinCab = useCallback(
    async (cabID: string, displayName: string) => {
      const { membership } = await api.joinCab(cabID, { display_name: displayName });
      if (!mountedRef.current) return;
      if (membership) {
        onCabsUpdated((prev) =>
          prev.map((c) =>
            c.id === cabID
              ? {
                  ...c,
                  membership_status: membership.status,
                  membership_role: membership.role,
                  display_name: membership.display_name,
                }
              : c,
          ),
        );
      }
      await onRefreshMe();
    },
    [api, onCabsUpdated, onRefreshMe],
  );

  const handleClipExtracted = useCallback(
    (clip: ClipItem) => {
      onClipsUpdated((prev) => upsertByID(prev, clip));
      window.requestAnimationFrame(() => {
        clipsSectionRef.current?.scrollIntoView({ behavior: "smooth", block: "start" });
      });
    },
    [onClipsUpdated],
  );

  const handleUploadClip = useCallback(
    async (clip: ClipItem) => {
      onAlert("");
      setUploadingClipIDs((prev) => new Set(prev).add(clip.id));
      try {
        const { job } = await api.uploadClip(clip.id, clip.title || undefined);
        if (!mountedRef.current) return;
        if (job) {
          onJobsUpdated((prev) => upsertByID(prev, job));
        }
      } catch (err) {
        if (!mountedRef.current) return;
        if (
          err instanceof APIError &&
          (err.code === "reauth_required" || err.code === "youtube_not_connected")
        ) {
          onNeedsReconnect();
        }
        onAlert(err instanceof Error ? err.message : "Failed to start YouTube upload.");
      } finally {
        if (mountedRef.current) {
          setUploadingClipIDs((prev) => {
            const next = new Set(prev);
            next.delete(clip.id);
            return next;
          });
        }
      }
    },
    [api, onAlert, onJobsUpdated, onNeedsReconnect],
  );

  const handleDeleteClip = useCallback(
    async (clip: ClipItem) => {
      const title = clip.title || "this clip";
      if (!window.confirm(`Delete "${title}"?`)) {
        return;
      }
      onAlert("");
      setDeletingClipIDs((prev) => new Set(prev).add(clip.id));
      try {
        await api.deleteClip(clip.id);
        if (!mountedRef.current) return;
        setActiveClipID((prev) => (prev === clip.id ? null : prev));
        onClipsUpdated((prev) => prev.filter((c) => c.id !== clip.id));
      } catch (err) {
        if (mountedRef.current) {
          onAlert(err instanceof Error ? err.message : "Failed to delete clip.");
        }
      } finally {
        if (mountedRef.current) {
          setDeletingClipIDs((prev) => {
            const next = new Set(prev);
            next.delete(clip.id);
            return next;
          });
        }
      }
    },
    [api, onAlert, onClipsUpdated],
  );

  const showCabName = cabs.length > 1;
  const noticeMessage = hasApprovedCab
    ? !autoClipsAvailable
      ? !hasLinkedTag || sortedClips.length === 0
        ? "Automatic clips are not available here."
        : ""
      : !hasLinkedTag
        ? "Ask an arcade admin to link your AMPass to get clips automatically."
        : ""
    : "";

  const clipsSection =
    hasApprovedCab || sortedClips.length > 0 ? (
      <section ref={clipsSectionRef} className="space-y-3">
        <div className="space-y-0.5">
          <h2 className="text-base font-semibold text-ink">Clips</h2>
          <p className="text-xs text-subtle">Clips delete after 24 hours</p>
        </div>

        {noticeMessage && sortedClips.length > 0 ? (
          <p className="rounded-xl border border-border bg-surface/70 px-3.5 py-2.5 text-xs text-muted">
            {noticeMessage}
          </p>
        ) : null}

        {sortedClips.length === 0 ? (
          <div className="rounded-2xl border border-border bg-surface px-5 py-8 text-center text-sm text-muted">
            {noticeMessage || "Songs you play show up here automatically."}
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            {visibleClips.map((clip) => {
              const latestJob = latestJobByClipID.get(clip.id);
              return (
                <ClipCard
                  key={clip.id}
                  clip={clip}
                  timezone={timezone}
                  showCabName={showCabName}
                  latestJob={latestJob}
                  youtubeConnected={youtubeConnected}
                  needsReconnect={needsReconnect}
                  connectHref={connectHref}
                  youtubeDisabledHint={youtubeDisabledHint}
                  isPlaying={activeClipID === clip.id}
                  isUploadingToYT={uploadingClipIDs.has(clip.id)}
                  isDeleting={deletingClipIDs.has(clip.id)}
                  isRetryingJob={Boolean(latestJob && retryingJobIDs.has(latestJob.id))}
                  onPlay={(clipID) => setActiveClipID(clipID)}
                  onUpload={(c) => void handleUploadClip(c)}
                  onDelete={(c) => void handleDeleteClip(c)}
                  onRetryJob={onRetryJob}
                />
              );
            })}
          </div>
        )}

        {hiddenClipCount > 0 ? (
          <button
            type="button"
            onClick={() => setVisibleClipCount(visibleClips.length + CLIPS_PAGE_SIZE)}
            className="min-h-11 w-full rounded-xl border border-border-strong bg-elevated px-4 text-sm font-semibold text-ink transition hover:bg-border"
          >
            Show more ({hiddenClipCount})
          </button>
        ) : null}
      </section>
    ) : null;

  // No approved cab: request/pending/blocked screen is the whole page (plus existing clips if any).
  if (!hasApprovedCab) {
    return (
      <div className="space-y-6">
        {cabs.length > 1 && gateCab ? (
          <select
            aria-label="Select cab"
            value={gateCab.id}
            onChange={(e) => setGateCabID(e.target.value)}
            className="min-h-11 w-full rounded-xl border border-border-strong bg-surface px-3.5 text-sm font-medium text-ink shadow-sm focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:w-auto"
          >
            {cabs.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
                {cabOptionSuffix(c)}
              </option>
            ))}
          </select>
        ) : null}

        {gateCab ? (
          <CabAccessGate
            cab={gateCab}
            initialDisplayName={arcadeDisplayName}
            onJoin={handleJoinCab}
            onRefresh={() => void onRefreshMe()}
          />
        ) : null}

        {clipsSection}
      </div>
    );
  }

  return (
    <div className="space-y-6">
      {clipsSection}

      <LiveView
        api={api}
        timezone={timezone}
        arcadeDisplayName={arcadeDisplayName}
        cabs={cabs}
        onJoinCab={handleJoinCab}
        onClipExtracted={handleClipExtracted}
        onCabsUpdated={onCabsUpdated}
        onRefreshMe={onRefreshMe}
        onAlert={onAlert}
      />
    </div>
  );
}
