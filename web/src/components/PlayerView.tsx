import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { APIError, type ArcadeAPI } from "../lib/api";
import {
  type ClipFilterState,
  DEFAULT_CLIP_FILTER,
  clipIsFailed,
  filterClips,
  hasActiveClipFilter,
} from "../lib/filters";
import { arcadeLoginURL, scrollBehavior, upsertByID } from "../lib/hub";
import { clipRetentionText, clipsFullMessage } from "../lib/storage";
import type { CabView, ClipItem, JobItem, PlayerAccess } from "../types";
import { AccessGate } from "./AccessGate";
import { ClipCard } from "./ClipCard";
import { useConfirmDialog } from "./ConfirmDialog";
import { LiveView } from "./LiveView";
import { LowSpaceBanner } from "./LowSpaceBanner";
import { ReportDialog } from "./ReportDialog";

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
  const [clipFilter, setClipFilter] = useState<ClipFilterState>(DEFAULT_CLIP_FILTER);
  const [visibleClipCount, setVisibleClipCount] = useState(CLIPS_PAGE_SIZE);
  const [uploadingClipIDs, setUploadingClipIDs] = useState<Set<string>>(() => new Set());
  const [deletingClipIDs, setDeletingClipIDs] = useState<Set<string>>(() => new Set());
  /** Set while a problem report is open. Without a clip, it is about a cab. */
  const [report, setReport] = useState<{ clip?: ClipItem } | null>(null);

  const updateClipFilter = useCallback(
    (updater: ClipFilterState | ((prev: ClipFilterState) => ClipFilterState)) => {
      setClipFilter(updater);
      setVisibleClipCount(CLIPS_PAGE_SIZE);
    },
    [],
  );

  const resetClipFilter = useCallback(() => {
    setClipFilter(DEFAULT_CLIP_FILTER);
    setVisibleClipCount(CLIPS_PAGE_SIZE);
  }, []);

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
      clips.toSorted(
        (a, b) =>
          new Date(b.created_at).getTime() - new Date(a.created_at).getTime() ||
          // Songs auto-saved in one batch share created_at.
          new Date(b.start_time).getTime() - new Date(a.start_time).getTime(),
      ),
    [clips],
  );

  const filteredClips = useMemo(
    () => filterClips(sortedClips, clipFilter),
    [sortedClips, clipFilter],
  );
  const clipFilterActive = hasActiveClipFilter(clipFilter);
  const hasAutoSavedClips = useMemo(
    () => sortedClips.some((c) => Boolean(c.auto_saved)),
    [sortedClips],
  );
  const hasFailedClips = useMemo(
    () => sortedClips.some((c) => clipIsFailed(c)),
    [sortedClips],
  );
  const showSourceFilter = hasAutoSavedClips || clipFilter.source !== "all";
  const showOutcomeFilter = hasFailedClips || hasAutoSavedClips || clipFilter.outcome !== "all";
  const showCabFilter = cabs.length > 1 || Boolean(clipFilter.cabID);
  const showClipFilterBar = sortedClips.length > 1 || clipFilterActive;

  // Keep the playing clip mounted when newer clips push it past the visible count.
  const activeClipIndex = filteredClips.findIndex((c) => c.id === activeClipID);
  const visibleClips = filteredClips.slice(0, Math.max(visibleClipCount, activeClipIndex + 1));
  const hiddenClipCount = filteredClips.length - visibleClips.length;

  const cabByID = useMemo(() => new Map(cabs.map((c) => [c.id, c])), [cabs]);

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
        clipsSectionRef.current?.scrollIntoView({ behavior: scrollBehavior(), block: "start" });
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
          ? "Ask an arcade admin to link your game tag to get clips automatically."
          : "";

  const retentionText = clipRetentionText(cabs);
  const fullCabs = cabs
    .map((cab) => ({ cab, message: clipsFullMessage(cab, clips) }))
    .filter(({ message }) => message);

  const clipsSection =
    approved || sortedClips.length > 0 ? (
      <section ref={clipsSectionRef} className="space-y-3">
        <div className="flex items-end justify-between gap-3">
          <div className="min-w-0 space-y-0.5">
            <h2 className="text-base font-semibold text-ink">Clips</h2>
            {retentionText ? <p className="text-xs text-subtle">{retentionText}</p> : null}
          </div>
          {approved && cabs.length > 0 ? (
            <button
              type="button"
              onClick={() => setReport({})}
              className="min-h-11 shrink-0 rounded-xl border border-border-strong bg-elevated px-3.5 text-xs font-semibold text-ink transition hover:bg-border"
            >
              Report a problem
            </button>
          ) : null}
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

        {showClipFilterBar ? (
          <div className="space-y-2.5 rounded-2xl border border-border bg-surface/70 p-3">
            <div className="relative">
              <input
                type="search"
                aria-label="Search clips"
                placeholder="Search clips (song, chart, cab)…"
                value={clipFilter.query}
                onChange={(e) => updateClipFilter((prev) => ({ ...prev, query: e.target.value }))}
                className="min-h-11 w-full rounded-xl border border-border-strong bg-bg px-3.5 pr-12 text-base text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:min-h-9 sm:pr-10 sm:text-sm"
              />
              {clipFilter.query ? (
                <button
                  type="button"
                  aria-label="Clear clip search"
                  onClick={() => updateClipFilter((prev) => ({ ...prev, query: "" }))}
                  className="absolute inset-y-0 right-0 inline-flex min-w-11 items-center justify-center rounded-r-xl text-sm font-semibold text-subtle transition hover:text-ink sm:min-w-9"
                >
                  ×
                </button>
              ) : null}
            </div>

            {showSourceFilter || showOutcomeFilter || showCabFilter || clipFilterActive ? (
              <div className="flex flex-wrap items-center gap-2">
                {showSourceFilter ? (
                  <div
                    role="group"
                    aria-label="Filter clips by source"
                    className="inline-flex flex-wrap items-center gap-1"
                  >
                    {(
                      [
                        ["all", "All"],
                        ["auto", "Auto"],
                        ["manual", "Manual"],
                      ] as const
                    ).map(([value, label]) => {
                      const active = clipFilter.source === value;
                      return (
                        <button
                          key={value}
                          type="button"
                          aria-pressed={active}
                          onClick={() => updateClipFilter((prev) => ({ ...prev, source: value }))}
                          className={`min-h-11 rounded-lg border px-2.5 text-xs font-medium transition sm:min-h-8 ${
                            active
                              ? "border-accent/65 bg-accent/20 text-ink"
                              : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
                          }`}
                        >
                          {label}
                        </button>
                      );
                    })}
                  </div>
                ) : null}

                {showOutcomeFilter ? (
                  <div
                    role="group"
                    aria-label="Filter clips by outcome"
                    className="inline-flex flex-wrap items-center gap-1"
                  >
                    {(
                      [
                        ["all", "All"],
                        ["passed", "Passed"],
                        ["failed", "Failed"],
                      ] as const
                    ).map(([value, label]) => {
                      const active = clipFilter.outcome === value;
                      return (
                        <button
                          key={value}
                          type="button"
                          aria-pressed={active}
                          onClick={() => updateClipFilter((prev) => ({ ...prev, outcome: value }))}
                          className={`min-h-11 rounded-lg border px-2.5 text-xs font-medium transition sm:min-h-8 ${
                            active
                              ? "border-accent/65 bg-accent/20 text-ink"
                              : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
                          }`}
                        >
                          {label}
                        </button>
                      );
                    })}
                  </div>
                ) : null}

                {showCabFilter ? (
                  <select
                    aria-label="Filter by cabinet"
                    value={clipFilter.cabID}
                    onChange={(e) =>
                      updateClipFilter((prev) => ({ ...prev, cabID: e.target.value }))
                    }
                    className="min-h-11 rounded-lg border border-border-strong bg-bg px-2.5 text-base text-ink focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:min-h-8 sm:text-sm"
                  >
                    <option value="">All cabs</option>
                    {cabs.map((cab) => (
                      <option key={cab.id} value={cab.id}>
                        {cab.name}
                      </option>
                    ))}
                  </select>
                ) : null}

                {clipFilterActive ? (
                  <div className="ml-auto flex flex-wrap items-center gap-2">
                    <span role="status" className="text-xs text-muted">
                      Showing {filteredClips.length} of {sortedClips.length}
                    </span>
                    <button
                      type="button"
                      onClick={resetClipFilter}
                      className="min-h-11 rounded-lg border border-border-strong bg-elevated px-2.5 text-xs font-semibold text-ink transition hover:bg-border sm:min-h-8"
                    >
                      Clear filters
                    </button>
                  </div>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : null}

        {sortedClips.length === 0 ? (
          <div className="rounded-2xl border border-border bg-surface px-5 py-8 text-center text-sm text-muted">
            {noticeMessage || "Songs you play show up here automatically."}
          </div>
        ) : filteredClips.length === 0 ? (
          <div className="rounded-2xl border border-border bg-surface px-5 py-8 text-center">
            <p className="text-sm text-muted">No clips match your filters.</p>
            <button
              type="button"
              onClick={resetClipFilter}
              className="mt-3 inline-flex min-h-11 items-center justify-center rounded-xl border border-border-strong bg-elevated px-4 text-sm font-semibold text-ink transition hover:bg-border sm:min-h-9"
            >
              Clear filters
            </button>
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
                  cabOnline={cabByID.get(clip.cab_id)?.online ?? true}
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
                  onReport={approved ? (c) => setReport({ clip: c }) : undefined}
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

      {access.live_view_level !== "none" && (access.live_view_level || access.live_view) ? (
        <LiveView
          api={api}
          timezone={timezone}
          cabs={cabs}
          liveViewLevel={access.live_view_level ?? (access.live_view ? "full" : "none")}
          onClipExtracted={handleClipExtracted}
          onCabsUpdated={onCabsUpdated}
          onAlert={onAlert}
        />
      ) : null}

      {clipsSection}

      {confirmDialog}
      {report ? (
        <ReportDialog
          api={api}
          timezone={timezone}
          cabs={cabs}
          clip={report.clip}
          onClose={() => setReport(null)}
        />
      ) : null}
    </div>
  );
}
