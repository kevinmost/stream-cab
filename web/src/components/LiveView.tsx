import { Suspense, lazy, useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import type { ArcadeAPI } from "../lib/api";
import { formatSpanDuration } from "../lib/hub";
import type {
  CabView,
  ClipItem,
  DVRAnnotationItem,
  DVRChunkItem,
  DVRSongItem,
  HLSGenerationItem,
} from "../types";
import { CabAccessGate, cabOptionSuffix, isCabApproved } from "./CabAccessGate";

const LazyDvrTimeline = lazy(() =>
  import("./DvrTimeline").then((m) => ({ default: m.DvrTimeline })),
);

const TIMELINE_POLL_INTERVAL_MS = 15_000;

function getSelectedCabStorageKey(slug: string): string {
  return slug ? `stream_cab_selected_cab::${slug}` : "stream_cab_selected_cab";
}

function readStoredCabID(slug: string): string {
  try {
    return window.localStorage.getItem(getSelectedCabStorageKey(slug)) || "";
  } catch {
    return "";
  }
}

function writeStoredCabID(slug: string, cabID: string): void {
  try {
    window.localStorage.setItem(getSelectedCabStorageKey(slug), cabID);
  } catch {
    // Ignore storage errors.
  }
}

function cabStatusDisplay(cab: CabView): {
  label: string;
  pillClass: string;
  dotClass: string;
} {
  if (!cab.online) {
    return {
      label: "Offline",
      pillClass: "border-border bg-elevated text-muted",
      dotClass: "bg-subtle",
    };
  }
  if (!cab.obs_connected) {
    return {
      label: "Online · OBS disconnected",
      pillClass: "border-warn/35 bg-warn/12 text-amber-200",
      dotClass: "bg-warn",
    };
  }
  if (!cab.recording_active) {
    return {
      label: "Online · Recording off",
      pillClass: "border-warn/35 bg-warn/12 text-amber-200",
      dotClass: "bg-warn",
    };
  }
  const spanLabel =
    cab.dvr_span_sec > 0 ? ` · ${formatSpanDuration(cab.dvr_span_sec)} buffered` : "";
  return {
    label: `Online · Recording${spanLabel}`,
    pillClass: "border-ok/35 bg-ok/12 text-emerald-200",
    dotClass: "bg-ok animate-pulse-dot",
  };
}

export interface LiveViewProps {
  api: ArcadeAPI;
  slug: string;
  timezone: string;
  arcadeDisplayName?: string;
  cabs: CabView[];
  onJoinCab: (cabID: string, displayName: string) => Promise<void>;
  onClipExtracted: (clip: ClipItem) => void;
  onCabsUpdated: (updater: (prev: CabView[]) => CabView[]) => void;
  onRefreshMe: () => Promise<void>;
  onAlert: (msg: string) => void;
}

export function LiveView(props: LiveViewProps) {
  // Always collapsed on page load — never persisted.
  const [open, setOpen] = useState(false);
  const panelId = useId();

  return (
    <section className="space-y-3">
      <button
        type="button"
        aria-expanded={open}
        aria-controls={panelId}
        onClick={() => setOpen((prev) => !prev)}
        className="flex min-h-12 w-full items-center justify-between gap-3 rounded-2xl border border-border bg-surface px-4 py-3 text-left transition hover:border-border-strong hover:bg-elevated/60"
      >
        <div className="min-w-0">
          <span className="block text-sm font-semibold text-ink">Live view</span>
          <span className="block text-xs text-muted">Watch and clip from the live timeline</span>
        </div>
        <svg
          viewBox="0 0 20 20"
          fill="currentColor"
          aria-hidden="true"
          className={`h-5 w-5 shrink-0 text-muted transition-transform duration-200 ${
            open ? "rotate-180" : ""
          }`}
        >
          <path
            fillRule="evenodd"
            d="M5.22 8.22a.75.75 0 0 1 1.06 0L10 11.94l3.72-3.72a.75.75 0 1 1 1.06 1.06l-4.25 4.25a.75.75 0 0 1-1.06 0L5.22 9.28a.75.75 0 0 1 0-1.06Z"
            clipRule="evenodd"
          />
        </svg>
      </button>

      {/* Only mounted while expanded so collapsing stops HLS, sprites, and polling. */}
      {open ? (
        <div id={panelId} className="space-y-4">
          <LiveViewBody {...props} />
        </div>
      ) : null}
    </section>
  );
}

function LiveViewBody({
  api,
  slug,
  timezone,
  arcadeDisplayName = "",
  cabs,
  onJoinCab,
  onClipExtracted,
  onCabsUpdated,
  onRefreshMe,
  onAlert,
}: LiveViewProps) {
  const [selectedCabID, setSelectedCabID] = useState<string>(() => {
    const saved = readStoredCabID(slug);
    if (saved && cabs.some((c) => c.id === saved)) return saved;
    const firstApproved = cabs.find(isCabApproved);
    return firstApproved?.id || cabs[0]?.id || "";
  });

  const [chunks, setChunks] = useState<DVRChunkItem[]>([]);
  const [hlsGenerations, setHlsGenerations] = useState<HLSGenerationItem[]>([]);
  const [hlsPlaylistURL, setHlsPlaylistURL] = useState("");
  const [annotations, setAnnotations] = useState<DVRAnnotationItem[]>([]);
  const [songs, setSongs] = useState<DVRSongItem[]>([]);
  const [loadingTimeline, setLoadingTimeline] = useState(false);
  const [extracting, setExtracting] = useState(false);

  const mountedRef = useRef(true);
  const timelineReqSeqRef = useRef(0);
  const selectedCabIDRef = useRef("");
  const lastTimelineCabStateRef = useRef<{
    cabId: string;
    online: boolean;
    recordingActive: boolean;
  } | null>(null);
  const prevCabStateRef = useRef<{
    cabId: string;
    online: boolean;
    recordingActive: boolean;
  } | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (cabs.length === 0) {
      setSelectedCabID("");
      return;
    }
    if (!cabs.some((c) => c.id === selectedCabID)) {
      const saved = readStoredCabID(slug);
      const next =
        saved && cabs.some((c) => c.id === saved)
          ? saved
          : cabs.find(isCabApproved)?.id || cabs[0].id;
      setSelectedCabID(next);
    }
  }, [cabs, slug, selectedCabID]);

  const selectedCab = useMemo(
    () => cabs.find((c) => c.id === selectedCabID) || cabs[0] || null,
    [cabs, selectedCabID],
  );
  const approvedForSelected = selectedCab ? isCabApproved(selectedCab) : false;

  useEffect(() => {
    selectedCabIDRef.current = selectedCab?.id || "";
  }, [selectedCab?.id]);

  const loadTimeline = useCallback(
    async (cabID: string, opts?: { silent?: boolean }) => {
      if (!cabID) return;
      const silent = Boolean(opts?.silent);
      const reqID = ++timelineReqSeqRef.current;
      if (!silent) setLoadingTimeline(true);
      try {
        const data = await api.getTimeline(cabID);
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (selectedCabIDRef.current === cabID) {
          setChunks(data.chunks || []);
          setHlsGenerations(data.hls_generations || []);
          setHlsPlaylistURL(data.hls_playlist_url || "");
          setAnnotations(data.annotations || []);
          setSongs(data.songs || []);
        }
        if (data.cab) {
          lastTimelineCabStateRef.current = {
            cabId: data.cab.id,
            online: data.cab.online,
            recordingActive: data.cab.recording_active,
          };
          onCabsUpdated((prev) => prev.map((c) => (c.id === data.cab.id ? data.cab : c)));
        }
      } catch (err) {
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (!silent && selectedCabIDRef.current === cabID) {
          onAlert(err instanceof Error ? err.message : "Could not load DVR timeline.");
        }
      } finally {
        if (mountedRef.current && reqID === timelineReqSeqRef.current && !silent) {
          setLoadingTimeline(false);
        }
      }
    },
    [api, onAlert, onCabsUpdated],
  );

  // Fetch timeline on mount / cab switch and poll silently every 15s while visible.
  useEffect(() => {
    if (!selectedCab?.id || !approvedForSelected) {
      setChunks([]);
      setHlsGenerations([]);
      setHlsPlaylistURL("");
      setAnnotations([]);
      setSongs([]);
      return;
    }
    void loadTimeline(selectedCab.id, { silent: false });
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void loadTimeline(selectedCab.id, { silent: true });
      }
    }, TIMELINE_POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [approvedForSelected, loadTimeline, selectedCab?.id]);

  // Refresh timeline immediately when a cab flips online or resumes recording.
  useEffect(() => {
    if (!selectedCab?.id || !approvedForSelected) {
      prevCabStateRef.current = null;
      return;
    }
    const prev = prevCabStateRef.current;
    const next = {
      cabId: selectedCab.id,
      online: selectedCab.online,
      recordingActive: selectedCab.recording_active,
    };
    prevCabStateRef.current = next;

    if (!prev || prev.cabId !== next.cabId) return;
    const cameOnline = !prev.online && next.online;
    const resumedRecording = !prev.recordingActive && next.recordingActive;
    if (!cameOnline && !resumedRecording) return;

    const lastFromTimeline = lastTimelineCabStateRef.current;
    if (
      lastFromTimeline &&
      lastFromTimeline.cabId === next.cabId &&
      lastFromTimeline.online === next.online &&
      lastFromTimeline.recordingActive === next.recordingActive
    ) {
      return;
    }
    void loadTimeline(next.cabId, { silent: true });
  }, [
    approvedForSelected,
    loadTimeline,
    selectedCab?.id,
    selectedCab?.online,
    selectedCab?.recording_active,
  ]);

  const handleCabChange = (cabID: string) => {
    setSelectedCabID(cabID);
    writeStoredCabID(slug, cabID);
  };

  const handleExtractClip = async (payload: {
    startTime: string;
    endTime: string;
    title: string;
  }): Promise<boolean> => {
    if (!selectedCab || extracting) return false;
    onAlert("");
    setExtracting(true);
    try {
      const { clip } = await api.extractClip(selectedCab.id, {
        start_time: payload.startTime,
        end_time: payload.endTime,
        title: payload.title,
      });
      if (!mountedRef.current) return false;
      if (clip) {
        onClipExtracted(clip);
      }
      return true;
    } catch (err) {
      if (mountedRef.current) {
        onAlert(err instanceof Error ? err.message : "Failed to queue clip extraction.");
      }
      return false;
    } finally {
      if (mountedRef.current) setExtracting(false);
    }
  };

  if (!selectedCab) return null;

  const status = cabStatusDisplay(selectedCab);

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        {cabs.length > 1 ? (
          <select
            aria-label="Select cab"
            value={selectedCab.id}
            onChange={(e) => handleCabChange(e.target.value)}
            className="min-h-11 rounded-xl border border-border-strong bg-surface px-3.5 text-sm font-medium text-ink shadow-sm focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
          >
            {cabs.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
                {cabOptionSuffix(c)}
              </option>
            ))}
          </select>
        ) : (
          <span className="text-sm font-semibold text-ink">{selectedCab.name}</span>
        )}

        <div
          role="status"
          className={`inline-flex items-center gap-2 rounded-full border px-3 py-1.5 text-xs font-medium ${status.pillClass}`}
        >
          <span className={`h-2 w-2 rounded-full ${status.dotClass}`} aria-hidden="true" />
          <span>{status.label}</span>
        </div>
      </div>

      {!approvedForSelected ? (
        <CabAccessGate
          cab={selectedCab}
          initialDisplayName={arcadeDisplayName}
          onJoin={onJoinCab}
          onRefresh={() => void onRefreshMe()}
        />
      ) : (
        <Suspense
          fallback={
            <div className="rounded-2xl border border-border bg-surface p-8 text-center text-sm text-muted">
              Loading live timeline…
            </div>
          }
        >
          <LazyDvrTimeline
            cab={selectedCab}
            chunks={chunks}
            hlsGenerations={hlsGenerations}
            hlsPlaylistUrl={hlsPlaylistURL}
            annotations={annotations}
            songs={songs}
            timezone={timezone}
            loading={loadingTimeline}
            extracting={extracting}
            onRefresh={() => void loadTimeline(selectedCab.id, { silent: false })}
            onExtract={handleExtractClip}
          />
        </Suspense>
      )}
    </div>
  );
}
