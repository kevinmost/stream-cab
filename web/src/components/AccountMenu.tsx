import { type FormEvent, useEffect, useId, useMemo, useRef, useState } from "react";
import { formatBytes, formatDuration } from "../lib/hub";
import type { GameProfile, JobItem } from "../types";

export interface AccountMenuProps {
  displayName: string;
  onSaveDisplayName: (name: string) => Promise<void>;
  // Player-only props (omit when in admin mode).
  isAdminView?: boolean;
  gameTags?: Record<string, string>;
  supportedGames?: GameProfile[];
  youtubeConnected?: boolean;
  needsReconnect?: boolean;
  connectHref?: string;
  disconnectingYT?: boolean;
  onDisconnectYouTube?: () => void;
  jobs?: JobItem[];
  retryingJobIDs?: Set<string>;
  archivingJobIDs?: Set<string>;
  archivingAllJobs?: boolean;
  onRetryJob?: (jobID: string) => void;
  onSetJobArchived?: (jobID: string, archived: boolean) => void;
  onArchiveAllJobs?: () => void;
  // Navigation & session props.
  switchArcadeHref: string;
  switchArcadeLabel: string;
  adminAction?:
    | { kind: "link"; label: string; href: string }
    | { kind: "button"; label: string; onClick: () => void };
  signingOut: boolean;
  onSignOut: () => void;
}

function jobBadge(job: JobItem): { label: string; className: string } {
  switch (job.status) {
    case "queued":
      return { label: "Queued", className: "border-border-strong bg-elevated text-muted" };
    case "uploading": {
      const pct =
        job.bytes_total > 0
          ? ` ${Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100))}%`
          : "";
      return {
        label: `Uploading${pct}`,
        className: "border-accent/40 bg-accent/15 text-indigo-200",
      };
    }
    case "done":
      return { label: "Unlisted", className: "border-ok/35 bg-ok/15 text-emerald-200" };
    case "failed":
      return { label: "Failed", className: "border-danger/35 bg-danger/15 text-red-200" };
    default:
      return { label: job.status, className: "border-border-strong bg-elevated text-muted" };
  }
}

export function AccountMenu({
  displayName,
  onSaveDisplayName,
  isAdminView = false,
  gameTags,
  supportedGames = [],
  youtubeConnected = false,
  needsReconnect = false,
  connectHref = "",
  disconnectingYT = false,
  onDisconnectYouTube,
  jobs = [],
  retryingJobIDs,
  archivingJobIDs,
  archivingAllJobs = false,
  onRetryJob,
  onSetJobArchived,
  onArchiveAllJobs,
  switchArcadeHref,
  switchArcadeLabel,
  adminAction,
  signingOut,
  onSignOut,
}: AccountMenuProps) {
  const [open, setOpen] = useState(false);
  const [editingName, setEditingName] = useState(false);
  const [nameDraft, setNameDraft] = useState("");
  const [savingName, setSavingName] = useState(false);
  const [nameError, setNameError] = useState("");
  const [showPastUploads, setShowPastUploads] = useState(false);
  const [showArchivedJobs, setShowArchivedJobs] = useState(false);

  const panelId = useId();
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const panelRef = useRef<HTMLDivElement | null>(null);
  const wasOpenRef = useRef(false);

  const closeMenu = () => {
    setOpen(false);
  };

  // Restore focus to trigger when closed.
  useEffect(() => {
    if (wasOpenRef.current && !open) {
      triggerRef.current?.focus();
    }
    wasOpenRef.current = open;
  }, [open]);

  // Close on Escape and outside click.
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        setOpen(false);
      }
    };
    const onPointerDown = (e: MouseEvent | TouchEvent) => {
      const target = e.target as Node;
      if (
        panelRef.current &&
        !panelRef.current.contains(target) &&
        triggerRef.current &&
        !triggerRef.current.contains(target)
      ) {
        setOpen(false);
      }
    };
    document.addEventListener("keydown", onKeyDown);
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("touchstart", onPointerDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("touchstart", onPointerDown);
    };
  }, [open]);

  const sortedJobs = useMemo(
    () =>
      jobs
        .slice()
        .sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime()),
    [jobs],
  );
  const activeJobs = useMemo(() => sortedJobs.filter((j) => !j.archived), [sortedJobs]);
  const archivedJobs = useMemo(() => sortedJobs.filter((j) => Boolean(j.archived)), [sortedJobs]);
  const archivableCount = activeJobs.filter((j) => j.status === "done").length;

  const gameNameByID = useMemo(
    () => new Map(supportedGames.map((g) => [g.id, g.name])),
    [supportedGames],
  );
  const linkedTags = Object.entries(gameTags || {}).filter(([, tag]) => Boolean(tag?.trim()));
  const ytConnectedClean = youtubeConnected && !needsReconnect;

  const handleSubmitName = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (savingName) return;
    const trimmed = nameDraft.trim();
    if (!trimmed) {
      setNameError("Enter 1–40 characters.");
      return;
    }
    setSavingName(true);
    setNameError("");
    try {
      await onSaveDisplayName(trimmed);
      setEditingName(false);
    } catch (err) {
      setNameError(err instanceof Error ? err.message : "Could not update display name.");
    } finally {
      setSavingName(false);
    }
  };

  const avatarInitial = displayName ? displayName.charAt(0).toUpperCase() : "";

  const renderJobRow = (job: JobItem, muted = false) => {
    const badge = jobBadge(job);
    const isActive = job.status === "queued" || job.status === "uploading";
    const pct =
      job.bytes_total > 0
        ? Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100))
        : 0;
    const meta = [
      job.cab_name || "",
      job.duration_sec > 0 ? formatDuration(job.duration_sec) : "",
      job.bytes_total > 0 ? formatBytes(job.bytes_total) : "",
    ]
      .filter(Boolean)
      .join(" · ");
    const needsReauth =
      job.error_code === "reauth_required" ||
      job.error_code === "youtube_not_connected" ||
      job.error_code === "authError" ||
      job.error_code === "forbidden";
    const tooLong = job.error_code === "videoTooLong";
    const isRetrying = Boolean(retryingJobIDs?.has(job.id));
    const isArchiving = Boolean(archivingJobIDs?.has(job.id)) || archivingAllJobs;

    return (
      <div
        key={job.id}
        className={`rounded-xl border border-border bg-bg/70 p-3 ${muted ? "opacity-75" : ""}`}
      >
        <div className="flex items-start justify-between gap-2">
          <div className="min-w-0">
            <div className="truncate text-xs font-semibold text-ink">{job.title}</div>
            {meta ? <div className="mt-0.5 text-[11px] text-muted">{meta}</div> : null}
          </div>
          <span
            className={`shrink-0 rounded-full border px-2 py-0.5 text-[11px] font-medium ${badge.className}`}
          >
            {badge.label}
          </span>
        </div>

        {isActive ? (
          <div className="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-elevated">
            {job.status === "uploading" && job.bytes_total > 0 ? (
              <div
                className="h-full rounded-full bg-accent transition-all duration-300"
                style={{ width: `${pct}%` }}
              />
            ) : (
              <div className="h-full w-2/5 animate-pulse rounded-full bg-accent/80" />
            )}
          </div>
        ) : null}

        {job.status === "done" && job.youtube_video_id ? (
          <div className="mt-2 flex flex-wrap items-center gap-1.5">
            <a
              href={`https://youtu.be/${encodeURIComponent(job.youtube_video_id)}`}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex min-h-9 items-center rounded-lg border border-border-strong bg-elevated px-2.5 text-xs font-medium text-ink transition hover:bg-border"
            >
              Watch
            </a>
            <a
              href={`https://studio.youtube.com/video/${encodeURIComponent(job.youtube_video_id)}/edit`}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex min-h-9 items-center rounded-lg border border-border-strong bg-elevated px-2.5 text-xs font-medium text-ink transition hover:bg-border"
            >
              Edit in Studio
            </a>
            {onSetJobArchived ? (
              <button
                type="button"
                disabled={isArchiving}
                onClick={() => onSetJobArchived(job.id, !job.archived)}
                className="ml-auto inline-flex min-h-9 items-center rounded-lg border border-border bg-surface px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
              >
                {archivingJobIDs?.has(job.id)
                  ? job.archived
                    ? "Restoring…"
                    : "Archiving…"
                  : job.archived
                    ? "Unarchive"
                    : "Archive"}
              </button>
            ) : null}
          </div>
        ) : null}

        {job.status === "failed" ? (
          <div className="mt-2 space-y-2">
            <p className="text-[11px] text-red-200">{job.error_message || "Upload failed."}</p>
            <div className="flex flex-wrap gap-1.5">
              {tooLong ? (
                <a
                  href="https://www.youtube.com/verify"
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex min-h-9 items-center rounded-lg border border-warn/40 bg-warn/15 px-2.5 text-xs font-semibold text-amber-100 transition hover:bg-warn/25"
                >
                  Verify channel
                </a>
              ) : null}
              {needsReauth && connectHref ? (
                <a
                  href={connectHref}
                  className="inline-flex min-h-9 items-center rounded-lg bg-accent px-2.5 text-xs font-semibold text-white transition hover:bg-accent-hover"
                >
                  Reconnect YouTube
                </a>
              ) : null}
              {job.can_retry && onRetryJob ? (
                <button
                  type="button"
                  disabled={isRetrying}
                  onClick={() => onRetryJob(job.id)}
                  className="inline-flex min-h-9 items-center rounded-lg border border-border-strong bg-elevated px-2.5 text-xs font-semibold text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {isRetrying ? "Retrying…" : "Retry"}
                </button>
              ) : null}
            </div>
          </div>
        ) : null}
      </div>
    );
  };

  return (
    <div className="relative">
      <button
        ref={triggerRef}
        type="button"
        aria-label="Account menu"
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-controls={panelId}
        onClick={() => setOpen((prev) => !prev)}
        className="flex h-11 w-11 items-center justify-center rounded-full border border-indigo-400/35 bg-indigo-500/15 text-sm font-bold text-indigo-100 transition hover:border-indigo-400/60 hover:bg-indigo-500/25 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
      >
        {avatarInitial ? (
          avatarInitial
        ) : (
          <svg
            className="h-5 w-5"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.8"
            aria-hidden="true"
          >
            <circle cx="12" cy="8" r="4" />
            <path d="M4 20c1.8-4 14.2-4 16 0" strokeLinecap="round" />
          </svg>
        )}
      </button>

      {open ? (
        <>
          {/* Mobile backdrop */}
          <div
            aria-hidden="true"
            onClick={closeMenu}
            className="fixed inset-0 z-40 bg-black/60 backdrop-blur-[1px] sm:hidden"
          />

          <div
            ref={panelRef}
            id={panelId}
            role="dialog"
            aria-label="Account"
            className="fixed inset-x-0 bottom-0 z-50 max-h-[85vh] overflow-y-auto rounded-t-2xl border border-border-strong bg-surface p-4 shadow-2xl shadow-black/60 sm:absolute sm:inset-x-auto sm:top-full sm:right-0 sm:bottom-auto sm:mt-2 sm:w-96 sm:rounded-2xl"
          >
            {/* Header + display name */}
            <div className="space-y-3 border-b border-border pb-3.5">
              <div className="flex items-start justify-between gap-2">
                <div className="min-w-0 flex-1">
                  <div className="text-[11px] font-medium uppercase tracking-wide text-subtle">
                    Display name
                  </div>
                  {editingName ? (
                    <form onSubmit={(e) => void handleSubmitName(e)} className="mt-1.5 space-y-2">
                      <input
                        type="text"
                        required
                        minLength={1}
                        maxLength={40}
                        autoFocus
                        value={nameDraft}
                        onChange={(e) => setNameDraft(e.target.value)}
                        placeholder="Display name"
                        aria-label="Display name"
                        className="min-h-11 w-full rounded-xl border border-border-strong bg-bg px-3 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
                      />
                      {nameError ? <p className="text-xs text-red-200">{nameError}</p> : null}
                      <div className="flex items-center gap-2">
                        <button
                          type="submit"
                          disabled={savingName}
                          className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl bg-accent px-3 text-xs font-semibold text-white transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
                        >
                          {savingName ? "Saving…" : "Save"}
                        </button>
                        <button
                          type="button"
                          disabled={savingName}
                          onClick={() => {
                            setEditingName(false);
                            setNameError("");
                          }}
                          className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl border border-border bg-bg px-3 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
                        >
                          Cancel
                        </button>
                      </div>
                    </form>
                  ) : (
                    <div className="mt-0.5 flex items-center gap-2">
                      <span className="truncate text-sm font-semibold text-ink">
                        {displayName || "Not set"}
                      </span>
                      <button
                        type="button"
                        onClick={() => {
                          setNameDraft(displayName);
                          setNameError("");
                          setEditingName(true);
                        }}
                        className="inline-flex min-h-8 shrink-0 items-center rounded-lg border border-border bg-bg px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
                      >
                        {displayName ? "Edit" : "Set name"}
                      </button>
                    </div>
                  )}
                </div>

                <button
                  type="button"
                  aria-label="Close account menu"
                  onClick={closeMenu}
                  className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-xl text-muted transition hover:bg-elevated hover:text-ink"
                >
                  <svg
                    className="h-5 w-5"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="2"
                    aria-hidden="true"
                  >
                    <path d="M6 6l12 12M18 6L6 18" strokeLinecap="round" />
                  </svg>
                </button>
              </div>
            </div>

            {!isAdminView ? (
              <>
                {/* Linked game tags */}
                <div className="space-y-1.5 border-b border-border py-3.5">
                  <div className="text-[11px] font-medium uppercase tracking-wide text-subtle">
                    Game tags
                  </div>
                  {linkedTags.length > 0 ? (
                    <div className="flex flex-wrap gap-1.5">
                      {linkedTags.map(([gameID, tag]) => (
                        <span
                          key={gameID}
                          className="inline-flex items-center gap-1 rounded-full border border-border-strong bg-elevated px-2.5 py-1 text-xs text-ink"
                        >
                          <span className="text-muted">
                            {gameNameByID.get(gameID) || gameID}:
                          </span>
                          <span className="font-mono font-medium">{tag}</span>
                        </span>
                      ))}
                    </div>
                  ) : (
                    <p className="text-xs text-muted">Not linked: ask an arcade admin</p>
                  )}
                </div>

                {/* YouTube connection */}
                <div className="space-y-2 border-b border-border py-3.5">
                  <div className="text-[11px] font-medium uppercase tracking-wide text-subtle">
                    YouTube
                  </div>
                  {ytConnectedClean ? (
                    <div className="space-y-2">
                      <div className="flex items-center gap-2 text-xs text-muted">
                        <span className="h-2 w-2 rounded-full bg-ok" aria-hidden="true" />
                        <span>Connected for this arcade</span>
                      </div>
                      <div className="flex flex-wrap gap-2">
                        {connectHref ? (
                          <a
                            href={connectHref}
                            className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl border border-border-strong bg-elevated px-3 text-xs font-semibold text-ink transition hover:bg-border"
                          >
                            Switch channel
                          </a>
                        ) : null}
                        {onDisconnectYouTube ? (
                          <button
                            type="button"
                            disabled={disconnectingYT}
                            onClick={onDisconnectYouTube}
                            className="inline-flex min-h-11 flex-1 items-center justify-center rounded-xl border border-border bg-bg px-3 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-55"
                          >
                            {disconnectingYT ? "Disconnecting…" : "Disconnect"}
                          </button>
                        ) : null}
                      </div>
                    </div>
                  ) : (
                    <div className="space-y-2">
                      {needsReconnect ? (
                        <p className="text-xs text-amber-200">
                          Reconnect YouTube to keep uploading clips here.
                        </p>
                      ) : (
                        <p className="text-xs text-muted">
                          Connect a personal or Brand Account for this arcade.
                        </p>
                      )}
                      {connectHref ? (
                        <a
                          href={connectHref}
                          className="inline-flex min-h-11 w-full items-center justify-center rounded-xl bg-accent px-3 text-xs font-semibold text-white transition hover:bg-accent-hover"
                        >
                          Connect YouTube
                        </a>
                      ) : null}
                    </div>
                  )}
                </div>

                {/* Past uploads */}
                {sortedJobs.length > 0 ? (
                  <div className="border-b border-border py-2">
                    <button
                      type="button"
                      aria-expanded={showPastUploads}
                      onClick={() => setShowPastUploads((prev) => !prev)}
                      className="flex min-h-11 w-full items-center justify-between gap-2 rounded-xl px-2 text-left text-sm font-medium text-ink transition hover:bg-elevated"
                    >
                      <span>Past uploads ({sortedJobs.length})</span>
                      <svg
                        viewBox="0 0 20 20"
                        fill="currentColor"
                        aria-hidden="true"
                        className={`h-4 w-4 text-muted transition-transform ${
                          showPastUploads ? "rotate-180" : ""
                        }`}
                      >
                        <path
                          fillRule="evenodd"
                          d="M5.22 8.22a.75.75 0 0 1 1.06 0L10 11.94l3.72-3.72a.75.75 0 1 1 1.06 1.06l-4.25 4.25a.75.75 0 0 1-1.06 0L5.22 9.28a.75.75 0 0 1 0-1.06Z"
                          clipRule="evenodd"
                        />
                      </svg>
                    </button>

                    {showPastUploads ? (
                      <div className="mt-2 space-y-2 pb-1.5">
                        {archivableCount > 0 && onArchiveAllJobs ? (
                          <div className="flex justify-end">
                            <button
                              type="button"
                              disabled={archivingAllJobs}
                              onClick={onArchiveAllJobs}
                              className="inline-flex min-h-9 items-center rounded-lg border border-border bg-bg px-2.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
                            >
                              {archivingAllJobs ? "Archiving…" : "Archive all"}
                            </button>
                          </div>
                        ) : null}

                        {activeJobs.map((job) => renderJobRow(job))}

                        {archivedJobs.length > 0 ? (
                          <div className="pt-1">
                            <button
                              type="button"
                              aria-expanded={showArchivedJobs}
                              onClick={() => setShowArchivedJobs((prev) => !prev)}
                              className="inline-flex min-h-10 items-center gap-1.5 rounded-lg px-2 text-xs font-medium text-muted transition hover:bg-elevated hover:text-ink"
                            >
                              <svg
                                viewBox="0 0 20 20"
                                fill="currentColor"
                                aria-hidden="true"
                                className={`h-3.5 w-3.5 transition-transform ${
                                  showArchivedJobs ? "rotate-90" : ""
                                }`}
                              >
                                <path
                                  fillRule="evenodd"
                                  d="M7.21 14.77a.75.75 0 0 1 .02-1.06L11.168 10 7.23 6.29a.75.75 0 1 1 1.04-1.08l4.5 4.25a.75.75 0 0 1 0 1.08l-4.5 4.25a.75.75 0 0 1-1.06-.02Z"
                                  clipRule="evenodd"
                                />
                              </svg>
                              <span>Archived ({archivedJobs.length})</span>
                            </button>

                            {showArchivedJobs ? (
                              <div className="mt-2 space-y-2">
                                {archivedJobs.map((job) => renderJobRow(job, true))}
                              </div>
                            ) : null}
                          </div>
                        ) : null}
                      </div>
                    ) : null}
                  </div>
                ) : null}
              </>
            ) : null}

            {/* Navigation & sign out */}
            <nav className="mt-2 space-y-1">
              <a
                href={switchArcadeHref}
                className="flex min-h-11 w-full items-center rounded-xl px-3 text-sm font-medium text-ink transition hover:bg-elevated"
              >
                {switchArcadeLabel}
              </a>

              {adminAction ? (
                adminAction.kind === "link" ? (
                  <a
                    href={adminAction.href}
                    className="flex min-h-11 w-full items-center rounded-xl px-3 text-sm font-medium text-ink transition hover:bg-elevated"
                  >
                    {adminAction.label}
                  </a>
                ) : (
                  <button
                    type="button"
                    onClick={() => {
                      closeMenu();
                      adminAction.onClick();
                    }}
                    className="flex min-h-11 w-full items-center rounded-xl px-3 text-left text-sm font-medium text-ink transition hover:bg-elevated"
                  >
                    {adminAction.label}
                  </button>
                )
              ) : null}

              <button
                type="button"
                disabled={signingOut}
                onClick={onSignOut}
                className="flex min-h-11 w-full items-center rounded-xl px-3 text-left text-sm font-medium text-muted transition hover:bg-elevated hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
              >
                {signingOut ? "Signing out…" : "Sign out"}
              </button>
            </nav>
          </div>
        </>
      ) : null}
    </div>
  );
}
