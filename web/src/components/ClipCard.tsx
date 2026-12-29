import { useEffect, useRef, useState } from "react";
import { formatDuration, formatExpiresIn, formatRecordedAt } from "../lib/hub";
import type { ClipItem, JobItem } from "../types";
import { ClipPlayer } from "./ClipPlayer";
import { HintButton } from "./HintButton";
import { MenuList } from "./MenuList";

export const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895;

export interface ClipCardProps {
  clip: ClipItem;
  timezone: string;
  showCabName: boolean;
  cabOnline?: boolean;
  latestJob?: JobItem;
  youtubeConnected: boolean;
  needsReconnect: boolean;
  connectHref: string;
  /** Set where YouTube cannot be used, to say why. */
  youtubeDisabledHint?: string;
  isPlaying: boolean;
  isUploadingToYT: boolean;
  isDeleting: boolean;
  isRetryingJob: boolean;
  onPlay: (clipID: string) => void;
  onUpload: (clip: ClipItem) => void;
  onDelete: (clip: ClipItem) => void;
  /** Absent for players who cannot report problems. */
  onReport?: (clip: ClipItem) => void;
  onRetryJob: (jobID: string) => void;
}

function activeClipStatusLabel(clip: ClipItem): string {
  switch (clip.status) {
    case "queued":
    case "extracting":
      return "Processing…";
    case "uploading": {
      if (clip.size_bytes > 0) {
        const pct = Math.min(99, Math.round((clip.bytes_uploaded / clip.size_bytes) * 100));
        return `Uploading ${pct}%`;
      }
      return "Uploading…";
    }
    default:
      return clip.status_detail || "Processing…";
  }
}

export function ClipCard({
  clip,
  timezone,
  showCabName,
  cabOnline = true,
  latestJob,
  youtubeConnected,
  needsReconnect,
  connectHref,
  youtubeDisabledHint,
  isPlaying,
  isUploadingToYT,
  isDeleting,
  isRetryingJob,
  onPlay,
  onUpload,
  onDelete,
  onReport,
  onRetryJob,
}: ClipCardProps) {
  const [thumbFailed, setThumbFailed] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const menuContainerRef = useRef<HTMLDivElement | null>(null);
  const menuButtonRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    setThumbFailed(false);
  }, [clip.thumbnail_url]);

  useEffect(() => {
    if (!menuOpen) return;
    const onPointerDown = (e: MouseEvent | TouchEvent) => {
      if (menuContainerRef.current && !menuContainerRef.current.contains(e.target as Node)) {
        setMenuOpen(false);
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("touchstart", onPointerDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("touchstart", onPointerDown);
    };
  }, [menuOpen]);

  const closeMenu = (returnFocus: boolean) => {
    setMenuOpen(false);
    if (returnFocus) menuButtonRef.current?.focus();
  };

  const title = clip.title || "Untitled clip";
  const isReady = clip.status === "ready";
  const isActive =
    clip.status === "queued" || clip.status === "extracting" || clip.status === "uploading";
  const isFailed = clip.status === "failed";

  const timeLabel = formatRecordedAt(clip.start_time, timezone);
  const exp = isReady ? formatExpiresIn(clip.expires_at) : "";
  const expLabel = exp === "Expired" ? exp : exp ? `Expires ${exp}` : "";
  const metaParts = [
    timeLabel !== "Unknown time" ? timeLabel : "",
    showCabName ? clip.cab_name || "" : "",
    expLabel,
  ].filter(Boolean);
  const durationLabel = clip.duration_sec > 0 ? formatDuration(clip.duration_sec) : "";
  const connectYouTubeRequired = !youtubeConnected || needsReconnect;

  const jobIsActive = latestJob && (latestJob.status === "queued" || latestJob.status === "uploading");
  const jobIsDone = latestJob && latestJob.status === "done" && Boolean(latestJob.youtube_video_id);
  const jobIsFailed = latestJob && latestJob.status === "failed";
  const jobPct =
    latestJob && latestJob.bytes_total > 0
      ? Math.min(99, Math.round((latestJob.bytes_uploaded / latestJob.bytes_total) * 100))
      : 0;
  const jobNeedsReauth =
    jobIsFailed &&
    (latestJob.error_code === "reauth_required" ||
      latestJob.error_code === "youtube_not_connected" ||
      latestJob.error_code === "authError" ||
      latestJob.error_code === "forbidden");
  const jobTooLong = jobIsFailed && latestJob.error_code === "videoTooLong";

  const clipPct =
    clip.size_bytes > 0
      ? Math.min(100, Math.round((clip.bytes_uploaded / clip.size_bytes) * 100))
      : 0;
  const showOverLimitWarning =
    isReady &&
    clip.duration_sec > YOUTUBE_UNVERIFIED_LIMIT_SEC &&
    !jobIsDone &&
    !youtubeDisabledHint;

  const hasThumb = Boolean(clip.thumbnail_url && !thumbFailed);

  return (
    <article className="flex flex-col overflow-hidden rounded-2xl border border-border bg-surface shadow-lg shadow-black/20">
      {/* 16:9 media area — no video element until user taps */}
      {isReady && clip.video_url ? (
        isPlaying ? (
          <ClipPlayer
            src={clip.video_url}
            title={title}
            poster={hasThumb ? clip.thumbnail_url : undefined}
            cabOnline={cabOnline}
            autoPlay
          />
        ) : (
          <button
            type="button"
            disabled={!cabOnline}
            onClick={() => onPlay(clip.id)}
            aria-label={cabOnline ? `Play ${title}` : `${title} (cab offline)`}
            className={`group relative aspect-video w-full overflow-hidden bg-elevated text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent ${cabOnline ? "" : "cursor-not-allowed opacity-70"}`}
          >
            {hasThumb ? (
              <img
                src={clip.thumbnail_url}
                alt=""
                loading="lazy"
                decoding="async"
                onError={() => setThumbFailed(true)}
                className="h-full w-full object-cover transition-transform duration-200 group-hover:scale-[1.015]"
              />
            ) : (
              <div className="flex h-full w-full items-center justify-center bg-gradient-to-br from-elevated to-bg">
                <svg
                  className="h-10 w-10 text-subtle/50"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="currentColor"
                  strokeWidth="1.5"
                  aria-hidden="true"
                >
                  <rect x="2" y="4" width="20" height="16" rx="2" />
                  <path d="M10 9l5 3-5 3V9z" fill="currentColor" stroke="none" />
                </svg>
              </div>
            )}

            <div className="pointer-events-none absolute inset-0 bg-gradient-to-t from-black/55 via-transparent to-transparent" />

            <span
              aria-hidden="true"
              className="absolute top-1/2 left-1/2 flex h-14 w-14 -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full border border-white/25 bg-black/65 text-white shadow-lg backdrop-blur-xs transition group-hover:scale-105 group-hover:bg-black/80"
            >
              <svg className="ml-0.5 h-7 w-7" viewBox="0 0 24 24" fill="currentColor">
                <path d="M8 5.14v14l11-7-11-7z" />
              </svg>
            </span>

            {durationLabel ? (
              <span className="pointer-events-none absolute right-2.5 bottom-2.5 rounded-md bg-black/75 px-1.5 py-0.5 font-mono text-xs font-medium text-white backdrop-blur-xs">
                {durationLabel}
              </span>
            ) : null}
          </button>
        )
      ) : isActive ? (
        <div className="relative flex aspect-video w-full flex-col items-center justify-center overflow-hidden bg-gradient-to-br from-elevated to-bg px-4 text-center">
          {hasThumb ? (
            <>
              <img
                src={clip.thumbnail_url}
                alt=""
                loading="lazy"
                decoding="async"
                onError={() => setThumbFailed(true)}
                className="absolute inset-0 h-full w-full object-cover brightness-75"
              />
              <div className="pointer-events-none absolute inset-0 bg-black/40" aria-hidden="true" />
            </>
          ) : null}
          <div
            className={`relative z-10 flex flex-col items-center gap-2.5 ${
              hasThumb
                ? "rounded-xl bg-black/60 px-4 py-2.5 shadow-lg backdrop-blur-xs"
                : "w-full gap-3"
            }`}
          >
            <div
              className="h-7 w-7 animate-spin rounded-full border-2 border-white/30 border-t-accent"
              aria-hidden="true"
            />
            <span className={`text-xs font-medium ${hasThumb ? "text-white" : "text-muted"}`}>
              {activeClipStatusLabel(clip)}
            </span>
            {!hasThumb || (clip.status === "uploading" && clip.size_bytes > 0) ? (
              <div className="w-2/3 max-w-52 overflow-hidden rounded-full bg-bg/80">
                {clip.status === "uploading" && clip.size_bytes > 0 ? (
                  <div
                    className="h-1.5 rounded-full bg-accent transition-all duration-300"
                    style={{ width: `${clipPct}%` }}
                  />
                ) : (
                  <div className="h-1.5 w-2/5 animate-pulse rounded-full bg-accent/80" />
                )}
              </div>
            ) : null}
          </div>
          {durationLabel ? (
            <span className="pointer-events-none absolute right-2.5 bottom-2.5 z-10 rounded-md bg-black/60 px-1.5 py-0.5 font-mono text-xs font-medium text-white/90">
              {durationLabel}
            </span>
          ) : null}
        </div>
      ) : null}

      {/* Card body */}
      <div className="flex flex-1 flex-col gap-3 p-4">
        <div className="min-w-0">
          <h3 className="line-clamp-2 break-words text-sm font-semibold leading-snug text-ink">
            {title}
          </h3>
          {metaParts.length > 0 ? (
            <p className="mt-1 truncate text-xs text-muted">{metaParts.join(" · ")}</p>
          ) : null}
        </div>

        {/* YouTube upload progress */}
        {isReady && jobIsActive ? (
          <div className="space-y-1.5">
            <div className="h-1.5 w-full overflow-hidden rounded-full bg-elevated">
              {latestJob.status === "uploading" && latestJob.bytes_total > 0 ? (
                <div
                  className="h-full rounded-full bg-accent transition-all duration-300"
                  style={{ width: `${jobPct}%` }}
                />
              ) : (
                <div className="h-full w-2/5 animate-pulse rounded-full bg-accent/80" />
              )}
            </div>
            <p className="text-xs text-muted">
              {latestJob.status === "uploading" && latestJob.bytes_total > 0
                ? `Uploading to YouTube · ${jobPct}%`
                : "Queued for YouTube…"}
            </p>
          </div>
        ) : null}

        {/* YouTube upload error */}
        {isReady && jobIsFailed ? (
          <div className="space-y-2">
            <div className="rounded-xl border border-danger/30 bg-danger/10 px-3 py-2 text-xs text-red-200">
              {latestJob.error_message || "YouTube upload failed."}
            </div>
            {jobTooLong || jobNeedsReauth || latestJob.can_retry ? (
              <div className="flex flex-wrap gap-2">
                {jobTooLong ? (
                  <a
                    href="https://www.youtube.com/verify"
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex min-h-11 items-center justify-center rounded-xl border border-warn/40 bg-warn/15 px-3.5 text-xs font-semibold text-amber-100 transition hover:bg-warn/25"
                  >
                    Verify channel
                  </a>
                ) : null}
                {jobNeedsReauth ? (
                  <a
                    href={connectHref}
                    className="inline-flex min-h-11 items-center justify-center rounded-xl bg-accent px-3.5 text-xs font-semibold text-white transition hover:bg-accent-hover"
                  >
                    Reconnect YouTube
                  </a>
                ) : null}
                {latestJob.can_retry ? (
                  <button
                    type="button"
                    disabled={isRetryingJob}
                    onClick={() => onRetryJob(latestJob.id)}
                    className="inline-flex min-h-11 items-center justify-center rounded-xl border border-border-strong bg-elevated px-3.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-55"
                  >
                    {isRetryingJob ? "Retrying…" : "Retry"}
                  </button>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : null}

        {/* Failed clip error + Delete */}
        {isFailed ? (
          <div className="mt-auto space-y-2.5">
            <div className="rounded-xl border border-danger/30 bg-danger/10 px-3 py-2 text-xs text-red-200">
              {clip.error_message || "Clip extraction failed."}
            </div>
            <div className="flex flex-wrap justify-end gap-2">
              {onReport ? (
                <button
                  type="button"
                  onClick={() => onReport(clip)}
                  className="inline-flex min-h-11 items-center justify-center rounded-xl border border-border-strong bg-elevated px-4 text-xs font-semibold text-ink transition hover:bg-border"
                >
                  Report a problem
                </button>
              ) : null}
              <button
                type="button"
                disabled={isDeleting}
                onClick={() => onDelete(clip)}
                className="inline-flex min-h-11 items-center justify-center rounded-xl border border-danger/35 bg-danger/10 px-4 text-xs font-semibold text-red-200 transition hover:bg-danger/20 disabled:cursor-not-allowed disabled:opacity-55"
              >
                {isDeleting ? "Deleting…" : "Delete"}
              </button>
            </div>
          </div>
        ) : null}

        {/* Ready clip actions */}
        {isReady ? (
          <div className="mt-auto space-y-2">
            {!cabOnline ? (
              <p role="status" className="text-xs text-amber-200">
                Cab offline — playback, download, and upload require the cab to be online.
              </p>
            ) : null}
            <div className="flex items-center gap-2">
              {clip.download_url ? (
                cabOnline ? (
                  <a
                    href={clip.download_url}
                    // The server's own file name wins over this one.
                    download={`${title}.mp4`}
                    className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl border border-border-strong bg-elevated px-3 text-xs font-semibold text-ink transition hover:bg-border"
                  >
                    Download
                  </a>
                ) : (
                  <button
                    type="button"
                    disabled
                    className="inline-flex min-h-11 flex-1 cursor-not-allowed items-center justify-center rounded-xl border border-border bg-elevated/60 px-3 text-xs font-semibold text-muted opacity-55"
                  >
                    Download
                  </button>
                )
              ) : null}

              {jobIsDone ? (
                <a
                  href={`https://youtu.be/${encodeURIComponent(latestJob.youtube_video_id!)}`}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl bg-accent px-3 text-xs font-semibold text-white transition hover:bg-accent-hover"
                >
                  Watch on YouTube
                </a>
              ) : jobIsActive ? null : youtubeDisabledHint ? (
                <HintButton label="YouTube" hint={youtubeDisabledHint} className="flex-1" />
              ) : connectYouTubeRequired ? (
                <a
                  href={connectHref}
                  className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl bg-accent px-3 text-xs font-semibold text-white transition hover:bg-accent-hover"
                >
                  Connect YouTube
                </a>
              ) : (
                <button
                  type="button"
                  disabled={!cabOnline || isUploadingToYT || isDeleting}
                  onClick={() => onUpload(clip)}
                  className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl bg-accent px-3 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                >
                  {isUploadingToYT ? "Starting…" : "YouTube"}
                </button>
              )}

              <div ref={menuContainerRef} className="relative shrink-0">
                <button
                  ref={menuButtonRef}
                  type="button"
                  aria-label="More options"
                  aria-haspopup="menu"
                  aria-expanded={menuOpen}
                  onClick={() => setMenuOpen((prev) => !prev)}
                  className="inline-flex min-h-11 min-w-11 items-center justify-center rounded-xl border border-border bg-bg text-base leading-none text-muted transition hover:border-border-strong hover:text-ink"
                >
                  <span aria-hidden="true">⋯</span>
                </button>
                {menuOpen ? (
                  <MenuList
                    label="More options"
                    onClose={closeMenu}
                    className="absolute right-0 bottom-full z-20 mb-1.5 min-w-36 rounded-xl border border-border-strong bg-elevated p-1 shadow-xl shadow-black/50"
                  >
                    {onReport ? (
                      <button
                        type="button"
                        role="menuitem"
                        tabIndex={-1}
                        onClick={() => {
                          closeMenu(true);
                          onReport(clip);
                        }}
                        className="flex min-h-11 w-full items-center rounded-lg px-3 text-left text-xs font-semibold whitespace-nowrap text-ink transition hover:bg-border"
                      >
                        Report a problem
                      </button>
                    ) : null}
                    <button
                      type="button"
                      role="menuitem"
                      tabIndex={-1}
                      disabled={isDeleting || isUploadingToYT}
                      onClick={() => {
                        closeMenu(true);
                        menuButtonRef.current?.focus();
                        onDelete(clip);
                      }}
                      className="flex min-h-11 w-full items-center rounded-lg px-3 text-left text-xs font-semibold text-red-200 transition hover:bg-danger/15 disabled:cursor-not-allowed disabled:opacity-50"
                    >
                      {isDeleting ? "Deleting…" : "Delete"}
                    </button>
                  </MenuList>
                ) : null}
              </div>
            </div>

            {showOverLimitWarning ? (
              <p className="text-[11px] leading-relaxed text-amber-200/90">
                Over 15:00 — uploading to YouTube requires a verified channel (
                <a
                  href="https://www.youtube.com/verify"
                  target="_blank"
                  rel="noopener noreferrer"
                  className="underline hover:text-white"
                >
                  youtube.com/verify
                </a>
                ).
              </p>
            ) : null}
          </div>
        ) : null}

        {/* Active clip remove menu */}
        {isActive ? (
          <div className="mt-auto flex justify-end">
            <div ref={menuContainerRef} className="relative">
              <button
                ref={menuButtonRef}
                type="button"
                aria-label="More options"
                aria-haspopup="menu"
                aria-expanded={menuOpen}
                onClick={() => setMenuOpen((prev) => !prev)}
                className="inline-flex min-h-11 min-w-11 items-center justify-center rounded-xl border border-border bg-bg text-base leading-none text-muted transition hover:border-border-strong hover:text-ink"
              >
                <span aria-hidden="true">⋯</span>
              </button>
              {menuOpen ? (
                <MenuList
                  label="More options"
                  onClose={closeMenu}
                  className="absolute right-0 bottom-full z-20 mb-1.5 min-w-36 rounded-xl border border-border-strong bg-elevated p-1 shadow-xl shadow-black/50"
                >
                  {onReport ? (
                    <button
                      type="button"
                      role="menuitem"
                      tabIndex={-1}
                      onClick={() => {
                        closeMenu(true);
                        onReport(clip);
                      }}
                      className="flex min-h-11 w-full items-center rounded-lg px-3 text-left text-xs font-semibold whitespace-nowrap text-ink transition hover:bg-border"
                    >
                      Report a problem
                    </button>
                  ) : null}
                  <button
                    type="button"
                    role="menuitem"
                    tabIndex={-1}
                    disabled={isDeleting}
                    onClick={() => {
                      closeMenu(true);
                      menuButtonRef.current?.focus();
                      onDelete(clip);
                    }}
                    className="flex min-h-11 w-full items-center rounded-lg px-3 text-left text-xs font-semibold text-red-200 transition hover:bg-danger/15 disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    {isDeleting ? "Deleting…" : "Delete"}
                  </button>
                </MenuList>
              ) : null}
            </div>
          </div>
        ) : null}
      </div>
    </article>
  );
}
