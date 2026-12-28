import { Suspense, lazy, useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from "react";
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
import { CabAccessGate, isCabApproved } from "./CabAccessGate";

const LazyDvrTimeline = lazy(() =>
  import("./DvrTimeline").then((m) => ({ default: m.DvrTimeline })),
);

const TIMELINE_POLL_INTERVAL_MS = 15_000;

const CHIP_OK = {
  pillClass: "border-ok/35 bg-ok/12 text-emerald-200",
  dotClass: "bg-ok animate-pulse-dot",
};
const CHIP_WARN = { pillClass: "border-warn/35 bg-warn/12 text-amber-200", dotClass: "bg-warn" };
const CHIP_DANGER = {
  pillClass: "border-danger/35 bg-danger/10 text-red-200",
  dotClass: "bg-danger",
};
const CHIP_NEUTRAL = { pillClass: "border-border bg-elevated text-muted", dotClass: "bg-subtle" };

function cabStatusDisplay(cab: CabView): { label: string; pillClass: string; dotClass: string } {
  if (!isCabApproved(cab)) {
    switch (cab.membership_status) {
      case "pending":
        return { label: "Access request pending", ...CHIP_WARN };
      case "blocked":
        return { label: "Access blocked", ...CHIP_DANGER };
      default:
        return { label: "Request access", ...CHIP_NEUTRAL };
    }
  }
  if (!cab.online) return { label: "Offline", ...CHIP_NEUTRAL };
  if (!cab.obs_connected) return { label: "Online · OBS disconnected", ...CHIP_WARN };
  if (!cab.recording_active) return { label: "Online · Recording off", ...CHIP_WARN };
  const buffered =
    cab.dvr_span_sec > 0 ? ` · ${formatSpanDuration(cab.dvr_span_sec)} buffered` : "";
  return { label: `Live · Recording${buffered}`, ...CHIP_OK };
}

export interface LiveViewProps {
  api: ArcadeAPI;
  timezone: string;
  arcadeDisplayName?: string;
  cabs: CabView[];
  onJoinCab: (cabID: string, displayName: string) => Promise<void>;
  onClipExtracted: (clip: ClipItem) => void;
  onCabsUpdated: (updater: (prev: CabView[]) => CabView[]) => void;
  onRefreshMe: () => Promise<void>;
  onAlert: (msg: string) => void;
}

export function LiveView({ cabs, ...rest }: LiveViewProps) {
  // Always collapsed on page load — never persisted. One cab at a time, so only one streams.
  const [openCabID, setOpenCabID] = useState("");
  const headingId = useId();

  return (
    <section aria-labelledby={headingId} className="space-y-3">
      <div className="space-y-0.5">
        <h2 id={headingId} className="text-base font-semibold text-ink">
          Live view
        </h2>
        <p className="text-xs text-subtle">Watch and clip from a cab's live timeline</p>
      </div>
      {cabs.map((cab) => (
        <CabLiveSection
          key={cab.id}
          {...rest}
          cab={cab}
          open={openCabID === cab.id}
          onToggle={() => setOpenCabID((prev) => (prev === cab.id ? "" : cab.id))}
        />
      ))}
    </section>
  );
}

type CabLiveProps = Omit<LiveViewProps, "cabs"> & { cab: CabView };

function CabLiveSection({
  open,
  onToggle,
  ...props
}: CabLiveProps & { open: boolean; onToggle: () => void }) {
  const { cab } = props;
  const panelId = useId();
  const sectionRef = useRef<HTMLDivElement | null>(null);
  const status = cabStatusDisplay(cab);

  // Opening a cab closes the one above it, which can move this one off the top of the screen.
  useLayoutEffect(() => {
    const el = sectionRef.current;
    if (open && el && el.getBoundingClientRect().top < 0) {
      el.scrollIntoView({ block: "start" });
    }
  }, [open]);

  return (
    <div
      ref={sectionRef}
      className="scroll-mt-4 rounded-2xl border border-border bg-surface shadow-xl shadow-black/25"
    >
      <h3>
        <button
          type="button"
          aria-expanded={open}
          aria-controls={open ? panelId : undefined}
          onClick={onToggle}
          className={`flex min-h-14 w-full items-center gap-3 px-4 py-3 text-left transition hover:bg-elevated/60 sm:px-5 ${
            open ? "rounded-t-2xl" : "rounded-2xl"
          }`}
        >
          <span className="flex min-w-0 flex-1 flex-col items-start gap-1.5 sm:flex-row sm:items-center sm:justify-between sm:gap-3">
            <span className="max-w-full truncate text-base font-semibold text-ink">{cab.name}</span>
            <span
              className={`inline-flex shrink-0 items-center gap-2 rounded-full border px-2.5 py-1 text-xs font-medium ${status.pillClass}`}
            >
              <span className={`h-2 w-2 rounded-full ${status.dotClass}`} aria-hidden="true" />
              {status.label}
            </span>
          </span>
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
      </h3>

      {/* Only mounted while expanded so collapsing stops HLS, sprites, and polling. */}
      {open ? (
        <div id={panelId} className="px-4 pt-1 pb-4 sm:px-5 sm:pb-5">
          <CabLivePanel {...props} />
        </div>
      ) : null}
    </div>
  );
}

function CabLivePanel({
  api,
  timezone,
  arcadeDisplayName = "",
  cab,
  onJoinCab,
  onClipExtracted,
  onCabsUpdated,
  onRefreshMe,
  onAlert,
}: CabLiveProps) {
  const cabID = cab.id;
  const approved = isCabApproved(cab);

  const [chunks, setChunks] = useState<DVRChunkItem[]>([]);
  const [hlsGenerations, setHlsGenerations] = useState<HLSGenerationItem[]>([]);
  const [hlsPlaylistURL, setHlsPlaylistURL] = useState("");
  const [annotations, setAnnotations] = useState<DVRAnnotationItem[]>([]);
  const [songs, setSongs] = useState<DVRSongItem[]>([]);
  const [loadingTimeline, setLoadingTimeline] = useState(false);
  const [extracting, setExtracting] = useState(false);

  const mountedRef = useRef(true);
  const timelineReqSeqRef = useRef(0);
  const lastTimelineCabStateRef = useRef<{
    online: boolean;
    recordingActive: boolean;
  } | null>(null);
  const prevCabStateRef = useRef<{
    online: boolean;
    recordingActive: boolean;
  } | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const loadTimeline = useCallback(
    async (opts?: { silent?: boolean }) => {
      const silent = Boolean(opts?.silent);
      const reqID = ++timelineReqSeqRef.current;
      if (!silent) setLoadingTimeline(true);
      try {
        const data = await api.getTimeline(cabID);
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        setChunks(data.chunks || []);
        setHlsGenerations(data.hls_generations || []);
        setHlsPlaylistURL(data.hls_playlist_url || "");
        setAnnotations(data.annotations || []);
        setSongs(data.songs || []);
        if (data.cab) {
          lastTimelineCabStateRef.current = {
            online: data.cab.online,
            recordingActive: data.cab.recording_active,
          };
          onCabsUpdated((prev) => prev.map((c) => (c.id === data.cab.id ? data.cab : c)));
        }
      } catch (err) {
        if (!mountedRef.current || reqID !== timelineReqSeqRef.current) return;
        if (!silent) {
          onAlert(err instanceof Error ? err.message : "Could not load DVR timeline.");
        }
      } finally {
        if (mountedRef.current && reqID === timelineReqSeqRef.current) {
          setLoadingTimeline(false);
        }
      }
    },
    [api, cabID, onAlert, onCabsUpdated],
  );

  // Fetch timeline on open and poll silently every 15s while visible.
  useEffect(() => {
    if (!approved) return;
    void loadTimeline();
    const timer = window.setInterval(() => {
      if (document.visibilityState === "visible") {
        void loadTimeline({ silent: true });
      }
    }, TIMELINE_POLL_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [approved, loadTimeline]);

  // Refresh timeline immediately when the cab flips online or resumes recording.
  useEffect(() => {
    if (!approved) {
      prevCabStateRef.current = null;
      return;
    }
    const prev = prevCabStateRef.current;
    const next = { online: cab.online, recordingActive: cab.recording_active };
    prevCabStateRef.current = next;

    if (!prev) return;
    const cameOnline = !prev.online && next.online;
    const resumedRecording = !prev.recordingActive && next.recordingActive;
    if (!cameOnline && !resumedRecording) return;

    const lastFromTimeline = lastTimelineCabStateRef.current;
    if (
      lastFromTimeline &&
      lastFromTimeline.online === next.online &&
      lastFromTimeline.recordingActive === next.recordingActive
    ) {
      return;
    }
    void loadTimeline({ silent: true });
  }, [approved, loadTimeline, cab.online, cab.recording_active]);

  const handleExtractClip = async (payload: {
    startTime: string;
    endTime: string;
    title: string;
  }): Promise<boolean> => {
    if (extracting) return false;
    onAlert("");
    setExtracting(true);
    try {
      const { clip } = await api.extractClip(cabID, {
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

  if (!approved) {
    return (
      <CabAccessGate
        cab={cab}
        initialDisplayName={arcadeDisplayName}
        onJoin={onJoinCab}
        onRefresh={() => void onRefreshMe()}
      />
    );
  }

  return (
    <Suspense
      fallback={
        <div className="p-8 text-center text-sm text-muted">
          Loading live timeline…
        </div>
      }
    >
      <LazyDvrTimeline
        cab={cab}
        chunks={chunks}
        hlsGenerations={hlsGenerations}
        hlsPlaylistUrl={hlsPlaylistURL}
        annotations={annotations}
        songs={songs}
        timezone={timezone}
        loading={loadingTimeline}
        extracting={extracting}
        onRefresh={() => void loadTimeline()}
        onExtract={handleExtractClip}
      />
    </Suspense>
  );
}
