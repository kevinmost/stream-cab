import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import { arcadeLoginURL } from "../lib/hub";
import { clipRetentionText, clipsFullMessage } from "../lib/storage";
import type { CabView, ClipItem, JobItem, PlayerAccess } from "../types";
import { AccessGate } from "./AccessGate";
import { ClipCard } from "./ClipCard";
import { useConfirmDialog } from "./ConfirmDialog";
import { LiveView } from "./LiveView";
import { LowSpaceBanner } from "./LowSpaceBanner";

export interface PlayerViewProps {
  api: ArcadeAPI;
  slug: string;
  timezone: string;
  arcadeName: string;
  displayName: string;
  access: PlayerAccess;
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
  onJoin: (displayName: string) => Promise<void>;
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
  arcadeName,
  displayName,
  access,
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
  onJoin,
  onRefreshMe,
  onAlert,
}: PlayerViewProps) {
  const { confirm, dialog: confirmDialog } = useConfirmDialog();
  const [activeClipID, setActiveClipID] = useState<string | null>(null);
  const [visibleClipCount, setVisibleClipCount] = useState(CLIPS_PAGE_SIZE);
  const [uploadingClipIDs, setUploadingClipIDs] = useState<Set<string>>(() => new Set());
  const [deletingClipIDs, setDeletingClipIDs] = useState<Set<string>>(() => new Set());

  const mountedRef = useRef(true);
  const clipsSectionRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // Drop activeClipID only if that clip is gone or no longer ready.
  useEffect(() => {
    if (!activeClipID) return;
    const match = clips.find((c) => c.id === activeClipID);
    if (!match || match.status !== "ready" || !match.video_url) {
      setActiveClipID(null);
    }
  }, [activeClipID, clips]);

  const approved = access.status === "approved";
  const hasLinkedTag = useMemo(
    () => Object.values(gameTags || {}).some((tag) => Boolean(tag?.trim())),
    [gameTags],
  );
  const autoClipsAvailable = useMemo(
    () => cabs.some((c) => Boolean(c.game_type?.trim()) && !c.auto_save_disabled),
    [cabs],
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

  const handleClipExtracted = useCallback(
    (clip: ClipItem, replacedID?: string) => {
      onClipsUpdated((prev) =>
        upsertByID(
          prev.filter((c) => c.id !== replacedID),
          clip,
        ),
      );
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
      const confirmed = await confirm({
        title: "Delete clip?",
        message: `Delete "${title}"?`,
        confirmLabel: "Delete clip",
      });
      if (!confirmed || !mountedRef.current) {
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
    [api, confirm, onAlert, onClipsUpdated],
  );

  const showCabName = cabs.length > 1;
  // Why new songs are not saved, if they are not.
  const noticeMessage = !approved
    ? ""
    : !autoClipsAvailable
      ? "Automatic clips are not available here."
      : !access.auto_save
        ? "Automatic clips are turned off for you. Ask an arcade admin to turn them on."
        : !hasLinkedTag
          ? "Ask an arcade admin to link your AMPass to get clips automatically."
          : "";

  const retentionText = clipRetentionText(cabs);
  const fullCabs = cabs
    .map((cab) => ({ cab, message: clipsFullMessage(cab, clips) }))
    .filter(({ message }) => message);

  const clipsSection =
    approved || sortedClips.length > 0 ? (
      <section ref={clipsSectionRef} className="space-y-3">
        <div className="space-y-0.5">
          <h2 className="text-base font-semibold text-ink">Clips</h2>
          {retentionText ? <p className="text-xs text-subtle">{retentionText}</p> : null}
        </div>

        {fullCabs.map(({ cab, message }) => (
          <p
            key={cab.id}
            role="status"
            className="rounded-xl border border-warn/35 bg-warn/10 px-3.5 py-2.5 text-xs text-amber-200"
          >
            {showCabName ? `${cab.name}: ` : ""}
            {message}
          </p>
        ))}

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

  return (
    <div className="space-y-6">
      {approved
        ? cabs
            .filter((cab) => cab.low_space)
            .map((cab) => (
              <LowSpaceBanner
                key={cab.id}
                cabName={cab.name}
                autoSavePaused={cab.auto_save_paused}
              >
                <p className="font-semibold">Please tell an arcade admin.</p>
              </LowSpaceBanner>
            ))
        : null}

      {approved ? null : (
        <AccessGate
          status={access.status}
          arcadeName={arcadeName}
          displayName={displayName}
          onJoin={onJoin}
          onRefresh={() => void onRefreshMe()}
        />
      )}

      {clipsSection}

      {access.live_view ? (
        <LiveView
          api={api}
          timezone={timezone}
          cabs={cabs}
          onClipExtracted={handleClipExtracted}
          onCabsUpdated={onCabsUpdated}
          onAlert={onAlert}
        />
      ) : null}

      {confirmDialog}
    </div>
  );
}
