import type Hls from "hls.js";
import {
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  DEFAULT_SONG_FILTER,
  type SongFilterState,
  type SongOutcome,
  filterTimelineSongs,
  hasActiveSongFilter,
} from "../lib/filters";
import { formatClockTime, formatDuration, formatScoreShort, formatSpanDuration, gradeForScore, scrollBehavior, songClipTitle } from "../lib/hub";
import type {
  CabView,
  DVRAnnotationItem,
  DVRChunkItem,
  DVRSongItem,
  HLSGenerationItem,
} from "../types";
import {
  type ParsedHLSGen,
  type WaveformChunk,
  buildDvrSessionList,
  clamp,
  computeAutoZoom,
  decodeWaveformBase64,
  findActiveTimelineContext,
  findChunkMatch,
  getHlsFragments,
  getHlsLiveEdgeWallMs,
  parseChunks,
  parseHLSGenerations,
  pickTickIntervalMs,
  spriteStyle,
  spriteStyleFromParsed,
  summarizeDvrPlayers,
  videoTimeToWallClock,
  wallClockToVideoTime,
} from "./dvrTimelineMath";
import { TimelineHoverCard } from "./TimelineHoverCard";
import {
  computeLaneLabelPlacements,
  formatShortPlayerLabel,
  getPlayerColor,
  playerColorKey,
} from "./timelinePlayerStyle";

export { spriteStyle };

export interface DvrTimelineProps {
  cab: CabView;
  chunks: DVRChunkItem[];
  hlsGenerations?: HLSGenerationItem[];
  hlsPlaylistUrl?: string;
  annotations?: DVRAnnotationItem[];
  songs?: DVRSongItem[];
  timezone: string;
  loading: boolean;
  extracting: boolean;
  onRefresh: () => void;
  onExtract: (payload: { startTime: string; endTime: string; title: string }) => Promise<boolean>;
}

const MIN_CLIP_MS = 5_000;
const MAX_CLIP_MS = 4 * 60 * 60_000;
const NUDGE_MS = 5_000;
const DEFAULT_SELECTION_MS = 15 * 60_000;
const YOUTUBE_UNVERIFIED_LIMIT_SEC = 895; // 14:55
const FILMSTRIP_TILE_W = 78;
const WAVEFORM_HEIGHT_PX = 48;
const HLS_NETWORK_BACKOFF_MS = [2_000, 4_000, 8_000, 15_000, 15_000, 15_000];
const HLS_MAX_NETWORK_RETRIES = HLS_NETWORK_BACKOFF_MS.length;
const HLS_MAX_MEDIA_RECOVERIES = 3;
const HLS_HEALTHY_RESET_MS = 5_000;
const HLS_LIVE_EDGE_THRESHOLD_MS = 12_000;

const PRESETS: { label: string; ms: number }[] = [
  { label: "Last 2m", ms: 2 * 60_000 },
  { label: "Last 5m", ms: 5 * 60_000 },
  { label: "Last 15m", ms: 15 * 60_000 },
  { label: "Last 30m", ms: 30 * 60_000 },
];

const ZOOM_WINDOWS: { label: string; ms: number }[] = [
  { label: "15m", ms: 15 * 60_000 },
  { label: "30m", ms: 30 * 60_000 },
  { label: "1h", ms: 60 * 60_000 },
  { label: "2h", ms: 2 * 60 * 60_000 },
  { label: "4h", ms: 4 * 60 * 60_000 },
];

export function DvrTimeline({
  cab,
  chunks,
  hlsGenerations = [],
  hlsPlaylistUrl = "",
  annotations = [],
  songs = [],
  timezone,
  loading,
  extracting,
  onRefresh,
  onExtract,
}: DvrTimelineProps) {
  const parsedChunks = useMemo(() => parseChunks(chunks), [chunks]);
  const hlsTimeline = useMemo(() => parseHLSGenerations(hlsGenerations), [hlsGenerations]);
  const hasTimelineData = parsedChunks.length > 0 || hlsTimeline.gens.length > 0;

  const minStartMs = useMemo(() => {
    const cands: number[] = [];
    if (parsedChunks.length > 0) cands.push(parsedChunks[0].startMs);
    if (hlsTimeline.minStartMs > 0) cands.push(hlsTimeline.minStartMs);
    return cands.length > 0 ? Math.min(...cands) : 0;
  }, [hlsTimeline.minStartMs, parsedChunks]);

  const maxEndMs = useMemo(() => {
    let max = 0;
    for (const item of parsedChunks) {
      if (item.endMs > max) max = item.endMs;
    }
    if (hlsTimeline.maxEndMs > max) max = hlsTimeline.maxEndMs;
    return max;
  }, [hlsTimeline.maxEndMs, parsedChunks]);

  const spanMs = Math.max(0, maxEndMs - minStartMs);
  const minSelectionMs = Math.min(MIN_CLIP_MS, Math.max(1000, spanMs));

  const { sideLanes, mySets } = useMemo(() => {
    type SidePlayerPill = {
      key: string;
      startMs: number;
      endMs: number;
      leftPct: number;
      widthPct: number;
      isMe: boolean;
      anyMapped: boolean;
      basicMode: boolean;
      label: string;
      shortLabel: string;
      colorKey: string;
    };
    type SideSongPill = {
      key: string;
      startMs: number;
      endMs: number;
      /** When to show the song's results, or its start if there are none. */
      seekMs: number;
      leftPct: number;
      widthPct: number;
      isMe: boolean;
      title: string;
      chart: string;
      playerLabel: string;
      playerColorKey: string;
      plate: string;
      songOutcome: SongOutcome;
      pillLabel: string;
      clipTitle: string;
      tooltip: string;
    };
    type SideLane = {
      side: 1 | 2;
      label: "P1" | "P2";
      players: SidePlayerPill[];
      songs: SideSongPill[];
    };

    const lanes: SideLane[] = [
      { side: 1, label: "P1", players: [], songs: [] },
      { side: 2, label: "P2", players: [], songs: [] },
    ];
    if (spanMs <= 0) {
      return { sideLanes: lanes, mySets: [] as SidePlayerPill[] };
    }

    const pushPlayer = (
      laneIdx: 0 | 1,
      key: string,
      rawStart: number,
      rawEnd: number,
      p: DVRAnnotationItem["players"][number],
      basicMode = false,
    ) => {
      if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
      if (rawEnd < minStartMs || rawStart > maxEndMs) return;
      const start = clamp(rawStart, minStartMs, maxEndMs);
      const end = clamp(Math.max(rawStart, rawEnd), minStartMs, maxEndMs);
      const leftPct = ((start - minStartMs) / spanMs) * 100;
      const widthPct = ((end - start) / spanMs) * 100;
      const isBasic = basicMode || p.label.trim().toLowerCase() === "basic mode";
      lanes[laneIdx].players.push({
        key,
        startMs: start,
        endMs: end,
        leftPct,
        widthPct,
        isMe: p.is_me,
        anyMapped: p.mapped,
        basicMode: isBasic,
        label: p.label,
        shortLabel: formatShortPlayerLabel(p.label) || p.label,
        colorKey: playerColorKey({ label: p.label, isMe: p.is_me, basicMode: isBasic }),
      });
    };

    annotations.forEach((ann, idx) => {
      const rawStart = Date.parse(ann.start_time);
      const rawEnd = Date.parse(ann.end_time);
      if (ann.basic_mode) {
        // Basic Mode always turns on both sides of the cab.
        const p = { label: "Basic Mode", raw_tag: "", mapped: false, is_me: false };
        pushPlayer(0, `basic-p1-${ann.start_time}-${idx}`, rawStart, rawEnd, p, true);
        pushPlayer(1, `basic-p2-${ann.start_time}-${idx}`, rawStart, rawEnd, p, true);
        return;
      }
      if (ann.side === 1 || ann.side === 2) {
        const laneIdx: 0 | 1 = ann.side === 1 ? 0 : 1;
        if (ann.players.length > 0) {
          const p = ann.players[0];
          const label = ann.players.map((x) => x.label).join(" · ");
          pushPlayer(laneIdx, `p${ann.side}-${ann.start_time}-${idx}`, rawStart, rawEnd, {
            ...p,
            label,
            is_me: ann.players.some((x) => x.is_me),
            mapped: ann.players.some((x) => x.mapped),
          });
        }
        return;
      }
      // Legacy annotations without explicit side: map players[0] -> P1, players[1] -> P2.
      if (ann.players[0]) {
        pushPlayer(0, `legacy-p1-${ann.start_time}-${idx}`, rawStart, rawEnd, ann.players[0]);
      }
      if (ann.players[1]) {
        pushPlayer(1, `legacy-p2-${ann.start_time}-${idx}`, rawStart, rawEnd, ann.players[1]);
      }
    });

    songs.forEach((song, idx) => {
      const rawStart = Date.parse(song.start_time);
      const rawEnd = Date.parse(song.end_time);
      if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd)) return;
      if (rawEnd < minStartMs || rawStart > maxEndMs) return;
      const start = clamp(rawStart, minStartMs, maxEndMs);
      const end = clamp(Math.max(rawStart, rawEnd), minStartMs, maxEndMs);
      const leftPct = ((start - minStartMs) / spanMs) * 100;
      const widthPct = ((end - start) / spanMs) * 100;
      const resultMs = Date.parse(song.result_at ?? "");
      const seekMs = Number.isFinite(resultMs) ? clamp(resultMs, start, end) : start;
      const baseTitle = song.title?.trim() || "";
      const outcomeLabel =
        song.outcome === "failed" ? "Failed" : song.outcome === "ended_early" ? "Ended early" : "";
      const hasAnySide = song.players.some((p) => p.side === 1 || p.side === 2);

      ([1, 2] as const).forEach((s) => {
        const laneIdx: 0 | 1 = s === 1 ? 0 : 1;
        let p = song.players.find((x) => x.side === s);
        if (!p && !hasAnySide && s === 1 && song.players.length > 0) {
          p = song.players[0];
        }
        const emptyTitleOnly = !p && s === 1 && song.players.length === 0 && (Boolean(baseTitle) || Boolean(outcomeLabel));
        if (!p && !emptyTitleOnly) return;

        const scoreK = formatScoreShort(p?.score);
        const resultLabel = outcomeLabel || (p?.result === "failed" ? "Failed" : "");
        const clipTitle = songClipTitle(baseTitle, p);
        // The player's name is in the row above, so the label leaves it out.
        const pillLabel =
          songClipTitle(baseTitle, p && { ...p, raw_tag: undefined }) || resultLabel || "Song";
        const exactScore = p?.score && p.score > 0 ? p.score.toLocaleString() : "";
        const tipDetails = [p?.label, p?.chart, exactScore || scoreK, gradeForScore(p?.score)].filter(Boolean).join(" ");
        const plate = p?.plate ? `${p.plate} GAME` : "";
        const tooltip = [baseTitle || "Song", tipDetails, plate, resultLabel].filter(Boolean).join(" — ");
        const isFailed = song.outcome === "failed" || p?.result === "failed";
        const isEndedEarly = song.outcome === "ended_early";
        const songOutcome: SongOutcome = isFailed
          ? "failed"
          : isEndedEarly
            ? "ended_early"
            : p?.result === "passed" || (p?.score ?? 0) > 0
              ? "passed"
              : "";

        const songPlayerLabel = p?.label?.trim() || "";
        lanes[laneIdx].songs.push({
          key: `s${s}-song-${song.start_time}-${idx}`,
          startMs: start,
          endMs: end,
          seekMs,
          leftPct,
          widthPct,
          isMe: Boolean(p?.is_me),
          title: baseTitle,
          chart: p?.chart?.trim() || "",
          playerLabel: songPlayerLabel,
          playerColorKey:
            songPlayerLabel || p?.is_me
              ? playerColorKey({ label: songPlayerLabel, isMe: Boolean(p?.is_me) })
              : "",
          plate: p?.plate?.trim() || "",
          songOutcome,
          pillLabel,
          clipTitle,
          tooltip,
        });
      });
    });

    for (const lane of lanes) {
      lane.players.sort((a, b) => a.startMs - b.startMs || a.endMs - b.endMs);
      lane.songs.sort((a, b) => a.startMs - b.startMs || a.endMs - b.endMs);
    }

    const visibleLanes = lanes.filter((l) => l.players.length > 0 || l.songs.length > 0);
    const mine = [...lanes[0].players, ...lanes[1].players]
      .filter((p) => p.isMe)
      .sort((a, b) => b.startMs - a.startMs);

    return { sideLanes: visibleLanes, mySets: mine };
  }, [annotations, maxEndMs, minStartMs, songs, spanMs]);
  const [mySetCursor, setMySetCursor] = useState(0);
  const [songFilter, setSongFilter] = useState<SongFilterState>(DEFAULT_SONG_FILTER);
  const [hoveredPill, setHoveredPill] = useState<{
    kind: "player" | "song";
    key: string;
    anchorX: number;
  } | null>(null);
  const [hoveredPlayerKey, setHoveredPlayerKey] = useState<string | null>(null);
  const [selectedPlayerKey, setSelectedPlayerKey] = useState<string | null>(null);
  const [playerCursor, setPlayerCursor] = useState(0);
  const [sessionsOnlyMine, setSessionsOnlyMine] = useState(false);

  useEffect(() => {
    setSongFilter(DEFAULT_SONG_FILTER);
    setHoveredPill(null);
    setHoveredPlayerKey(null);
    setSelectedPlayerKey(null);
    setPlayerCursor(0);
    setSessionsOnlyMine(false);
    setVideoMuted(true);
  }, [cab.id]);

  const [startMs, setStartMs] = useState(0);
  const [endMs, setEndMs] = useState(0);
  const [customTitle, setCustomTitle] = useState("");
  const lastAutoTitleRef = useRef<string>("");
  const [activeDrag, setActiveDrag] = useState<"start" | "end" | null>(null);
  const [hoverMs, setHoverMs] = useState<number | null>(null);
  const [pinnedPreview, setPinnedPreview] = useState<"start" | "end">("end");
  const [validationError, setValidationError] = useState("");
  const [zoom, setZoom] = useState(1);
  const [viewportWidth, setViewportWidth] = useState(720);
  const [editorWidthPx, setEditorWidthPx] = useState(752);
  const [scrollLeft, setScrollLeft] = useState(0);
  const [playheadMs, setPlayheadMs] = useState(0);
  const [videoPlaying, setVideoPlaying] = useState(false);
  const [videoMuted, setVideoMuted] = useState(true);
  const [hlsError, setHlsError] = useState("");
  const [hlsReloadNonce, setHlsReloadNonce] = useState(0);

  const maxZoom = useMemo(
    () =>
      spanMs > 0
        ? clamp(Math.ceil(spanMs / (5 * 60_000)), 1, Math.max(48, spanMs / ZOOM_WINDOWS[0].ms))
        : 1,
    [spanMs],
  );
  const clampedZoom = clamp(zoom, 1, maxZoom);
  const innerTrackWidthPx = Math.max(viewportWidth, Math.round(viewportWidth * clampedZoom));
  const maxScrollLeft = Math.max(0, innerTrackWidthPx - viewportWidth);
  const effectiveScrollLeft = clamp(scrollLeft, 0, maxScrollLeft);

  const initializedCabRef = useRef<string>("");
  const prevMaxEndMsRef = useRef<number>(0);
  const pendingScrollTargetRef = useRef<{ midMs: number; align: "center" | "end" } | null>(null);
  const editorWrapRef = useRef<HTMLDivElement | null>(null);
  const scrollRef = useRef<HTMLDivElement | null>(null);
  const trackRef = useRef<HTMLDivElement | null>(null);
  const waveformCanvasRef = useRef<HTMLCanvasElement | null>(null);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const hlsRef = useRef<Hls | null>(null);
  const hlsStoppedRef = useRef(false);
  const hlsGensRef = useRef<ParsedHLSGen[]>([]);
  const pendingSeekWallMsRef = useRef<{ wallMs: number; autoPlay: boolean } | null>(null);
  const shouldResumeRef = useRef(false);
  const prevHlsCabIdRef = useRef<string>("");
  const manifestRetryCountRef = useRef(0);
  const mediaRecoverCountRef = useRef(0);
  const retryTimerRef = useRef<number | null>(null);
  const healthyTimerRef = useRef<number | null>(null);
  const hlsFatalErrorRef = useRef(false);
  const videoStalledRef = useRef(false);
  const prevCabStateRef = useRef<{ cabId: string; online: boolean; recordingActive: boolean }>({
    cabId: cab.id,
    online: cab.online,
    recordingActive: cab.recording_active,
  });

  const clearHlsTimers = useCallback(() => {
    if (retryTimerRef.current !== null) {
      window.clearTimeout(retryTimerRef.current);
      retryTimerRef.current = null;
    }
    if (healthyTimerRef.current !== null) {
      window.clearTimeout(healthyTimerRef.current);
      healthyTimerRef.current = null;
    }
  }, []);

  const clearHealthyTimer = useCallback(() => {
    if (healthyTimerRef.current !== null) {
      window.clearTimeout(healthyTimerRef.current);
      healthyTimerRef.current = null;
    }
  }, []);

  const pauseHlsLoading = useCallback(() => {
    if (hlsRef.current && !hlsStoppedRef.current) {
      hlsRef.current.stopLoad();
      hlsStoppedRef.current = true;
    }
  }, []);

  const resumeHlsLoading = useCallback((startPosition = -1) => {
    if (hlsRef.current && hlsStoppedRef.current) {
      hlsStoppedRef.current = false;
      hlsRef.current.startLoad(startPosition);
    }
  }, []);

  const scheduleHealthyReset = useCallback(() => {
    if (mediaRecoverCountRef.current === 0 || healthyTimerRef.current !== null) return;
    healthyTimerRef.current = window.setTimeout(() => {
      healthyTimerRef.current = null;
      mediaRecoverCountRef.current = 0;
    }, HLS_HEALTHY_RESET_MS);
  }, []);

  const handleRetryHls = useCallback(() => {
    clearHlsTimers();
    manifestRetryCountRef.current = 0;
    mediaRecoverCountRef.current = 0;
    hlsFatalErrorRef.current = false;
    videoStalledRef.current = false;
    setHlsError("");
    setHlsReloadNonce((n) => n + 1);
  }, [clearHlsTimers]);

  useEffect(() => {
    hlsGensRef.current = hlsTimeline.gens;
  }, [hlsTimeline.gens]);

  const applyVideoSeekSec = useCallback(
    (video: HTMLVideoElement, sec: number, autoPlay: boolean) => {
      const seekable = video.seekable;
      let clamped = sec;
      if (seekable && seekable.length > 0) {
        const minSeek = seekable.start(0);
        const maxSeek = seekable.end(seekable.length - 1);
        clamped = clamp(sec, minSeek, Math.max(minSeek, maxSeek - 0.1));
      } else {
        const maxMedia = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : sec;
        clamped = clamp(sec, 0, Math.max(0, maxMedia - 0.1));
      }
      if (hlsRef.current && hlsStoppedRef.current && document.visibilityState === "visible") {
        resumeHlsLoading(clamped);
      }
      video.currentTime = clamped;
      if (autoPlay) {
        void video.play().catch(() => {
          // Ignore autoplay policy rejections.
        });
      }
    },
    [resumeHlsLoading],
  );

  const seekVideoToWallMs = useCallback(
    (wallMs: number, autoPlay = false) => {
      const video = videoRef.current;
      const sec = wallClockToVideoTime(wallMs, video, hlsRef.current, hlsGensRef.current);
      setPlayheadMs(wallMs);
      if (!video || sec === null || video.readyState < 1) {
        pendingSeekWallMsRef.current = { wallMs, autoPlay };
        return;
      }
      applyVideoSeekSec(video, sec, autoPlay);
    },
    [applyVideoSeekSec],
  );

  // Re-attach player when cab comes back online or resumes recording while errored/ended/stalled.
  useEffect(() => {
    const prev = prevCabStateRef.current;
    prevCabStateRef.current = {
      cabId: cab.id,
      online: cab.online,
      recordingActive: cab.recording_active,
    };

    if (prev.cabId !== cab.id || !hlsPlaylistUrl) return;
    const cameOnline = !prev.online && cab.online;
    const resumedRecording = !prev.recordingActive && cab.recording_active;
    if (!cameOnline && !resumedRecording) return;

    const video = videoRef.current;
    const needsRecover =
      hlsFatalErrorRef.current ||
      videoStalledRef.current ||
      Boolean(video?.ended) ||
      Boolean(video?.error) ||
      Boolean(video && video.readyState < 2 && video.played.length > 0);

    if (needsRecover) {
      handleRetryHls();
    }
  }, [cab.id, cab.online, cab.recording_active, handleRetryHls, hlsPlaylistUrl]);

  // Attach hls.js (or native HLS on iOS/Safari) whenever a cab's HLS playlist becomes available.
  useEffect(() => {
    const video = videoRef.current;
    clearHlsTimers();
    manifestRetryCountRef.current = 0;
    mediaRecoverCountRef.current = 0;
    hlsFatalErrorRef.current = false;
    videoStalledRef.current = false;

    if (prevHlsCabIdRef.current !== cab.id) {
      prevHlsCabIdRef.current = cab.id;
      pendingSeekWallMsRef.current = null;
      shouldResumeRef.current = false;
    }

    if (!video || !hlsPlaylistUrl) {
      if (hlsRef.current) {
        hlsRef.current.destroy();
        hlsRef.current = null;
      }
      setHlsError("");
      setVideoPlaying(false);
      return;
    }

    setHlsError("");
    let destroyed = false;

    const savePlaybackStateForReload = (el: HTMLVideoElement, activeHls: Hls | null) => {
      if (el.readyState < 1 || el.currentTime <= 0) return;
      const wasPlaying = !el.paused && !el.ended;
      if (!pendingSeekWallMsRef.current) {
        const wallMs = videoTimeToWallClock(el, activeHls, hlsGensRef.current);
        const liveEdgeMs = getHlsLiveEdgeWallMs(activeHls, hlsGensRef.current);
        if (
          wallMs !== null &&
          liveEdgeMs !== null &&
          liveEdgeMs - wallMs > HLS_LIVE_EDGE_THRESHOLD_MS
        ) {
          pendingSeekWallMsRef.current = { wallMs, autoPlay: wasPlaying };
        }
      }
      shouldResumeRef.current = wasPlaying;
    };

    const flushPendingSeek = (allowGenFallback: boolean) => {
      const pending = pendingSeekWallMsRef.current;
      const currentVideo = videoRef.current;
      if (!pending || !currentVideo) return;
      const activeHls = hlsRef.current;
      if (!allowGenFallback && activeHls && !getHlsFragments(activeHls)) {
        return;
      }
      const sec = wallClockToVideoTime(pending.wallMs, currentVideo, activeHls, hlsGensRef.current);
      if (sec === null) return;
      const autoPlay = pending.autoPlay || shouldResumeRef.current;
      pendingSeekWallMsRef.current = null;
      shouldResumeRef.current = false;
      applyVideoSeekSec(currentVideo, sec, autoPlay);
    };

    const maybeResumePlayback = () => {
      if (pendingSeekWallMsRef.current || !shouldResumeRef.current) return;
      const currentVideo = videoRef.current;
      if (!currentVideo) return;
      shouldResumeRef.current = false;
      void currentVideo.play().catch(() => {
        // Ignore autoplay policy rejections.
      });
    };

    let cleanupInner: (() => void) | undefined;

    const attachNativeHLS = () => {
      if (destroyed) return;
      if (video.canPlayType("application/vnd.apple.mpegurl")) {
        video.src = hlsPlaylistUrl;
        const onLoaded = () => {
          if (destroyed) return;
          flushPendingSeek(true);
          maybeResumePlayback();
        };
        const onNativeError = () => {
          if (destroyed) return;
          clearHealthyTimer();
          hlsFatalErrorRef.current = true;
          setHlsError("Unable to play live preview stream.");
        };
        video.addEventListener("loadedmetadata", onLoaded);
        video.addEventListener("error", onNativeError);
        cleanupInner = () => {
          savePlaybackStateForReload(video, null);
          clearHlsTimers();
          video.removeEventListener("loadedmetadata", onLoaded);
          video.removeEventListener("error", onNativeError);
          video.pause();
          video.removeAttribute("src");
          video.load();
        };
        return;
      }
      setHlsError("This browser does not support HLS video playback.");
    };

    void import("hls.js")
      .then(({ default: HlsCtor }) => {
        if (destroyed) return;
        if (!HlsCtor.isSupported()) {
          attachNativeHLS();
          return;
        }
        const hls = new HlsCtor({
          enableWorker: true,
          lowLatencyMode: false,
          backBufferLength: 60,
          maxBufferLength: 30,
          liveSyncDurationCount: 2,
          xhrSetup: (xhr) => {
            xhr.withCredentials = true;
          },
        });
        hlsRef.current = hls;
        hlsStoppedRef.current = false;
        hls.loadSource(hlsPlaylistUrl);
        hls.attachMedia(video);
        hls.on(HlsCtor.Events.MANIFEST_PARSED, () => {
          if (destroyed) return;
          setHlsError("");
          hlsFatalErrorRef.current = false;
          manifestRetryCountRef.current = 0;
          flushPendingSeek(false);
          maybeResumePlayback();
        });
        hls.on(HlsCtor.Events.LEVEL_LOADED, () => {
          if (destroyed) return;
          flushPendingSeek(true);
          maybeResumePlayback();
        });
        hls.on(HlsCtor.Events.FRAG_BUFFERED, () => {
          if (destroyed) return;
          setHlsError("");
          hlsFatalErrorRef.current = false;
          videoStalledRef.current = false;
          manifestRetryCountRef.current = 0;
          scheduleHealthyReset();
          flushPendingSeek(true);
          maybeResumePlayback();
          if (
            !pendingSeekWallMsRef.current &&
            (document.visibilityState === "hidden" || (video.paused && !shouldResumeRef.current))
          ) {
            pauseHlsLoading();
          }
        });
        hls.on(HlsCtor.Events.ERROR, (_event, data) => {
          if (destroyed || !data.fatal) return;
          clearHealthyTimer();
          hlsFatalErrorRef.current = true;
          const status = data.response?.code;
          const isTransientStatus = status === 503 || status === 502 || status === 504;
          const isManifestFailure =
            data.details === HlsCtor.ErrorDetails.MANIFEST_LOAD_ERROR ||
            data.details === HlsCtor.ErrorDetails.MANIFEST_LOAD_TIMEOUT ||
            data.details === HlsCtor.ErrorDetails.MANIFEST_PARSING_ERROR ||
            data.details === HlsCtor.ErrorDetails.LEVEL_LOAD_ERROR ||
            data.details === HlsCtor.ErrorDetails.LEVEL_LOAD_TIMEOUT;

          if (data.type === HlsCtor.ErrorTypes.NETWORK_ERROR || isTransientStatus) {
            if (retryTimerRef.current !== null) return;
            const attempt = manifestRetryCountRef.current;
            if (attempt >= HLS_MAX_NETWORK_RETRIES) {
              setHlsError(
                status === 503
                  ? "Cab stream offline — tunnel did not reconnect."
                  : "Live preview connection lost.",
              );
              return;
            }
            manifestRetryCountRef.current = attempt + 1;
            const delayMs = HLS_NETWORK_BACKOFF_MS[attempt];
            const delaySec = Math.round(delayMs / 1000);
            setHlsError(
              status === 503
                ? `Cab stream offline — retrying in ${delaySec}s (${attempt + 1}/${HLS_MAX_NETWORK_RETRIES})…`
                : `Live preview interrupted — retrying in ${delaySec}s (${attempt + 1}/${HLS_MAX_NETWORK_RETRIES})…`,
            );
            retryTimerRef.current = window.setTimeout(() => {
              retryTimerRef.current = null;
              if (destroyed || hlsRef.current !== hls) return;
              hlsStoppedRef.current = false;
              if (isManifestFailure) {
                hls.loadSource(hlsPlaylistUrl);
                hls.startLoad();
              } else {
                hls.startLoad();
              }
            }, delayMs);
          } else if (data.type === HlsCtor.ErrorTypes.MEDIA_ERROR) {
            const attempt = mediaRecoverCountRef.current;
            if (attempt >= HLS_MAX_MEDIA_RECOVERIES) {
              setHlsError("Live preview playback failed after multiple recovery attempts.");
              return;
            }
            mediaRecoverCountRef.current = attempt + 1;
            setHlsError(`Recovering live preview playback (${attempt + 1}/${HLS_MAX_MEDIA_RECOVERIES})…`);
            hls.recoverMediaError();
          } else {
            setHlsError("Unable to play live preview stream.");
          }
        });
        cleanupInner = () => {
          savePlaybackStateForReload(video, hls);
          clearHlsTimers();
          hls.destroy();
          if (hlsRef.current === hls) hlsRef.current = null;
          video.pause();
          video.removeAttribute("src");
          video.load();
        };
      })
      .catch(() => {
        attachNativeHLS();
      });

    return () => {
      destroyed = true;
      if (cleanupInner) {
        cleanupInner();
      } else {
        clearHlsTimers();
      }
    };
  }, [
    applyVideoSeekSec,
    cab.id,
    clearHealthyTimer,
    clearHlsTimers,
    hlsPlaylistUrl,
    hlsReloadNonce,
    pauseHlsLoading,
    scheduleHealthyReset,
  ]);

  useEffect(() => {
    const onVisibilityChange = () => {
      if (document.visibilityState === "hidden") {
        pauseHlsLoading();
      } else if (videoRef.current && !videoRef.current.paused && !videoRef.current.ended) {
        resumeHlsLoading();
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => document.removeEventListener("visibilitychange", onVisibilityChange);
  }, [pauseHlsLoading, resumeHlsLoading]);

  // Observe scroll viewport width for crisp waveform canvas sizing, ruler ticks, and filmstrip tile density.
  useEffect(() => {
    const el = scrollRef.current;
    const wrapEl = editorWrapRef.current;
    if (!el && !wrapEl) return;
    const measure = () => {
      if (el && el.clientWidth > 0) setViewportWidth(el.clientWidth);
      if (wrapEl && wrapEl.clientWidth > 0) setEditorWidthPx(wrapEl.clientWidth);
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(measure);
    if (el) ro.observe(el);
    if (wrapEl) ro.observe(wrapEl);
    return () => ro.disconnect();
  }, [hasTimelineData]);

  useEffect(() => {
    if (!hoveredPill) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setHoveredPill(null);
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [hoveredPill]);

  const applyPendingScroll = (behavior: ScrollBehavior) => {
    const target = pendingScrollTargetRef.current;
    const el = scrollRef.current;
    if (!target || !el || spanMs <= 0) return false;
    if (clampedZoom <= 1) {
      el.scrollLeft = 0;
      setScrollLeft(0);
      pendingScrollTargetRef.current = null;
      return true;
    }
    const totalW = el.scrollWidth;
    const viewW = el.clientWidth;
    if (totalW <= viewW || viewW <= 0) return false;
    const ratio = clamp((target.midMs - minStartMs) / spanMs, 0, 1);
    const targetX = ratio * totalW;
    const nextLeft = clamp(
      target.align === "end" ? targetX - viewW + 24 : targetX - viewW / 2,
      0,
      totalW - viewW,
    );
    if (behavior === "smooth") {
      el.scrollTo({ left: nextLeft, behavior: scrollBehavior() });
    } else {
      el.scrollLeft = nextLeft;
    }
    setScrollLeft(Math.round(nextLeft));
    pendingScrollTargetRef.current = null;
    return true;
  };

  useEffect(() => {
    if (!pendingScrollTargetRef.current) return;
    const raf = window.requestAnimationFrame(() => {
      applyPendingScroll("auto");
    });
    return () => window.cancelAnimationFrame(raf);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [clampedZoom, innerTrackWidthPx, minStartMs, parsedChunks.length, spanMs, viewportWidth]);

  const scrollToTimestamp = (targetMs: number, align: "center" | "end" = "center") => {
    const el = scrollRef.current;
    if (!el || spanMs <= 0 || clampedZoom <= 1) return;
    const totalW = el.scrollWidth;
    const viewW = el.clientWidth;
    if (totalW <= viewW) return;
    const ratio = clamp((targetMs - minStartMs) / spanMs, 0, 1);
    const targetX = ratio * totalW;
    const nextLeft = clamp(align === "end" ? targetX - viewW + 24 : targetX - viewW / 2, 0, totalW - viewW);
    el.scrollTo({ left: nextLeft, behavior: scrollBehavior() });
    setScrollLeft(Math.round(nextLeft));
  };

  const zoomAndScroll = (nextZoom: number, midMs: number, align: "center" | "end") => {
    pendingScrollTargetRef.current = { midMs, align };
    if (nextZoom === clampedZoom) {
      window.requestAnimationFrame(() => {
        applyPendingScroll("smooth");
      });
      return;
    }
    setZoom(nextZoom);
  };

  const zoomToSelection = (selStart: number, selEnd: number) => {
    zoomAndScroll(computeAutoZoom(spanMs, selEnd - selStart, maxZoom), (selStart + selEnd) / 2, "center");
  };

  const showLast = (durationMs: number) => {
    zoomAndScroll(clamp(spanMs / durationMs, 1, maxZoom), maxEndMs, "end");
  };

  // Initialize selection to the last 15 minutes (auto-zoomed so it fills ~50% of the viewport)
  // when opening a cab or when first footage arrives, keep the end handle pinned to the live edge
  // if already parked there, and clamp existing manual selection safely on other refreshes.
  useEffect(() => {
    if (!hasTimelineData) {
      initializedCabRef.current = "";
      prevMaxEndMsRef.current = 0;
      pendingScrollTargetRef.current = null;
      setStartMs(0);
      setEndMs(0);
      setPlayheadMs(0);
      setZoom(1);
      setScrollLeft(0);
      return;
    }

    if (initializedCabRef.current !== cab.id) {
      initializedCabRef.current = cab.id;
      prevMaxEndMsRef.current = maxEndMs;
      const nextEnd = maxEndMs;
      const nextStart = Math.max(minStartMs, nextEnd - DEFAULT_SELECTION_MS);
      setStartMs(nextStart);
      setEndMs(nextEnd);
      setPlayheadMs(nextEnd);
      const initZoom = computeAutoZoom(spanMs, nextEnd - nextStart, maxZoom);
      pendingScrollTargetRef.current = { midMs: (nextStart + nextEnd) / 2, align: "center" };
      setZoom(initZoom);
      if (initZoom <= 1) {
        setScrollLeft(0);
      }
      setPinnedPreview("end");
      setCustomTitle("");
      lastAutoTitleRef.current = "";
      setValidationError("");
      return;
    }

    const prevMaxEnd = prevMaxEndMsRef.current;
    prevMaxEndMsRef.current = maxEndMs;

    const maxValidStart = Math.max(minStartMs, maxEndMs - minSelectionMs);
    const minValidEnd = Math.min(maxEndMs, minStartMs + minSelectionMs);
    setStartMs((prev) =>
      prev === 0 ? Math.max(minStartMs, maxEndMs - DEFAULT_SELECTION_MS) : clamp(prev, minStartMs, maxValidStart),
    );
    setEndMs((prev) => {
      if (prev === 0) {
        return maxEndMs;
      }
      if (prevMaxEnd > 0 && maxEndMs > prevMaxEnd && prev >= prevMaxEnd - 2000) {
        return maxEndMs;
      }
      return clamp(prev, minValidEnd, maxEndMs);
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cab.id, hasTimelineData, maxEndMs, minSelectionMs, minStartMs]);

  const effectiveStartMs = hasTimelineData ? clamp(startMs, minStartMs, maxEndMs) : 0;
  const effectiveEndMs = hasTimelineData ? clamp(endMs, effectiveStartMs, maxEndMs) : 0;
  const effectivePlayheadMs = hasTimelineData
    ? clamp(playheadMs || effectiveEndMs, minStartMs, maxEndMs)
    : 0;
  const selectedSec = Math.max(0, (effectiveEndMs - effectiveStartMs) / 1000);
  const exceedsUnverifiedLimit = selectedSec > YOUTUBE_UNVERIFIED_LIMIT_SEC;

  // Decode base64 waveform peaks per chunk once per manifest update.
  const waveformData = useMemo(() => {
    const list: WaveformChunk[] = [];
    let maxPeak = 0;
    for (const item of parsedChunks) {
      const peaks = decodeWaveformBase64(item.chunk.waveform_peaks);
      if (!peaks || peaks.length === 0) continue;
      for (let i = 0; i < peaks.length; i += 1) {
        if (peaks[i] > maxPeak) maxPeak = peaks[i];
      }
      list.push({
        startMs: item.startMs,
        endMs: item.endMs,
        intervalMs:
          item.chunk.waveform_interval_ms && item.chunk.waveform_interval_ms > 0
            ? item.chunk.waveform_interval_ms
            : 500,
        peaks,
      });
    }
    return {
      chunks: list,
      hasAny: list.length > 0,
      normCeiling: Math.max(maxPeak, 64),
    };
  }, [parsedChunks]);

  // Draw mirrored YouTube-style audio waveform onto a viewport-sized canvas (zero stretching at any zoom).
  useEffect(() => {
    const canvas = waveformCanvasRef.current;
    if (!canvas || parsedChunks.length === 0 || spanMs <= 0) return;

    const cssWidth = Math.max(1, viewportWidth);
    const cssHeight = WAVEFORM_HEIGHT_PX;
    const dpr = Math.min(typeof window !== "undefined" ? window.devicePixelRatio || 1 : 1, 2);

    const targetW = Math.round(cssWidth * dpr);
    const targetH = Math.round(cssHeight * dpr);
    if (canvas.width !== targetW || canvas.height !== targetH) {
      canvas.width = targetW;
      canvas.height = targetH;
    }

    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, cssWidth, cssHeight);

    const visStartMs = minStartMs + (effectiveScrollLeft / innerTrackWidthPx) * spanMs;
    const visEndMs = minStartMs + ((effectiveScrollLeft + cssWidth) / innerTrackWidthPx) * spanMs;
    const visSpanMs = Math.max(1, visEndMs - visStartMs);

    const midY = cssHeight / 2;
    const maxAmp = midY - 3;

    // Subtle baseline across covered chunk segments intersecting the visible window.
    ctx.fillStyle = "rgba(148, 163, 184, 0.22)";
    for (const item of parsedChunks) {
      if (item.endMs < visStartMs || item.startMs > visEndMs) continue;
      const x0 = ((item.startMs - visStartMs) / visSpanMs) * cssWidth;
      const x1 = ((item.endMs - visStartMs) / visSpanMs) * cssWidth;
      ctx.fillRect(x0, midY - 0.5, Math.max(1, x1 - x0), 1);
    }

    if (!waveformData.hasAny) return;

    const stride = 2;
    const barW = 1;
    let chunkCursor = 0;

    for (let x = 0; x < cssWidth; x += stride) {
      const t0 = visStartMs + (x / cssWidth) * visSpanMs;
      const t1 = visStartMs + ((x + stride) / cssWidth) * visSpanMs;

      while (chunkCursor < waveformData.chunks.length && waveformData.chunks[chunkCursor].endMs < t0) {
        chunkCursor += 1;
      }

      let peak = -1;
      for (let cIdx = chunkCursor; cIdx < waveformData.chunks.length; cIdx += 1) {
        const wc = waveformData.chunks[cIdx];
        if (wc.startMs > t1) break;
        const i0 = Math.max(0, Math.floor((t0 - wc.startMs) / wc.intervalMs));
        const i1 = Math.min(wc.peaks.length - 1, Math.floor((t1 - wc.startMs) / wc.intervalMs));
        for (let i = i0; i <= i1; i += 1) {
          if (wc.peaks[i] > peak) peak = wc.peaks[i];
        }
      }

      if (peak < 0) continue;

      const tMid = (t0 + t1) / 2;
      const inSelection = tMid >= effectiveStartMs && tMid <= effectiveEndMs;
      ctx.fillStyle = inSelection ? "#a5b4fc" : "rgba(148, 163, 184, 0.42)";

      const amp = Math.max(1, (peak / waveformData.normCeiling) * maxAmp);
      ctx.fillRect(x, midY - amp, barW, amp * 2);
    }
  }, [
    effectiveEndMs,
    effectiveScrollLeft,
    effectiveStartMs,
    innerTrackWidthPx,
    minStartMs,
    parsedChunks,
    spanMs,
    viewportWidth,
    waveformData,
  ]);

  // Virtualize fixed ~78px 16:9 filmstrip tiles across the visible viewport so zooming reveals
  // more distinct 5-second frames instead of stretching existing tiles.
  const filmstripTiles = useMemo(() => {
    if (parsedChunks.length === 0 || spanMs <= 0) return [];
    const totalTiles = Math.max(1, Math.ceil(innerTrackWidthPx / FILMSTRIP_TILE_W));
    const tileW = innerTrackWidthPx / totalTiles;
    const firstIdx = Math.max(0, Math.floor(effectiveScrollLeft / tileW) - 2);
    const lastIdx = Math.min(
      totalTiles - 1,
      Math.ceil((effectiveScrollLeft + viewportWidth) / tileW) + 2,
    );
    const tiles: { idx: number; leftPx: number; widthPx: number; style: CSSProperties | undefined }[] = [];
    for (let i = firstIdx; i <= lastIdx; i += 1) {
      const ts = minStartMs + ((i + 0.5) / totalTiles) * spanMs;
      tiles.push({
        idx: i,
        leftPx: i * tileW,
        widthPx: tileW,
        style: spriteStyleFromParsed(ts, parsedChunks) || undefined,
      });
    }
    return tiles;
  }, [effectiveScrollLeft, innerTrackWidthPx, minStartMs, parsedChunks, spanMs, viewportWidth]);

  // Adaptive ruler ticks along the top edge of the inner zoomed track, virtualized to the viewport.
  const rulerTicks = useMemo(() => {
    if (!hasTimelineData || spanMs <= 0) return [];
    const interval = pickTickIntervalMs(spanMs, innerTrackWidthPx);
    const first = Math.ceil(minStartMs / interval) * interval;
    const minPx = effectiveScrollLeft - 120;
    const maxPx = effectiveScrollLeft + viewportWidth + 120;
    const ticks: { ts: number; pct: number }[] = [];
    for (let ts = first; ts <= maxEndMs; ts += interval) {
      const pct = ((ts - minStartMs) / spanMs) * 100;
      const px = (pct / 100) * innerTrackWidthPx;
      if (px >= minPx && px <= maxPx && pct >= 0 && pct <= 100) {
        ticks.push({ ts, pct });
      }
    }
    return ticks;
  }, [effectiveScrollLeft, hasTimelineData, innerTrackWidthPx, maxEndMs, minStartMs, spanMs, viewportWidth]);

  const setZoomAnchored = (nextZoomRaw: number, anchorTsOverride?: number) => {
    const nextZoom = clamp(nextZoomRaw, 1, maxZoom);
    if (nextZoom === clampedZoom) return;
    const el = scrollRef.current;
    const anchorMs =
      anchorTsOverride !== undefined
        ? anchorTsOverride
        : pinnedPreview === "start"
          ? effectiveStartMs
          : effectiveEndMs;
    const prevRatio = spanMs > 0 ? clamp((anchorMs - minStartMs) / spanMs, 0, 1) : 0;
    const prevViewportOffset =
      el && el.scrollWidth > 0 ? prevRatio * el.scrollWidth - el.scrollLeft : (el?.clientWidth ?? viewportWidth) / 2;

    setZoom(nextZoom);
    window.requestAnimationFrame(() => {
      const node = scrollRef.current;
      if (!node) return;
      if (nextZoom <= 1) {
        node.scrollLeft = 0;
        setScrollLeft(0);
        return;
      }
      const nextScrollW = node.scrollWidth;
      const nextLeft = clamp(prevRatio * nextScrollW - prevViewportOffset, 0, Math.max(0, nextScrollW - node.clientWidth));
      node.scrollLeft = nextLeft;
      setScrollLeft(Math.round(nextLeft));
    });
  };

  const previewMode: "start" | "end" | "preview" =
    activeDrag === "start"
      ? "start"
      : activeDrag === "end"
        ? "end"
        : hoverMs !== null
          ? "preview"
          : pinnedPreview;

  const previewTsMs =
    previewMode === "start"
      ? effectiveStartMs
      : previewMode === "end"
        ? effectiveEndMs
        : (hoverMs ?? effectivePlayheadMs);

  const previewLabel =
    previewMode === "start" ? "Start" : previewMode === "end" ? "End" : "Preview";

  const previewMatch = useMemo(
    () => findChunkMatch(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const previewSprite = useMemo(
    () => spriteStyleFromParsed(previewTsMs, parsedChunks),
    [parsedChunks, previewTsMs],
  );
  const showScrubOverlay = activeDrag !== null || (!videoPlaying && hoverMs !== null);

  const startSprite = useMemo(
    () => spriteStyleFromParsed(effectiveStartMs, parsedChunks),
    [parsedChunks, effectiveStartMs],
  );
  const endSprite = useMemo(
    () => spriteStyleFromParsed(effectiveEndMs, parsedChunks),
    [parsedChunks, effectiveEndMs],
  );

  const timeFromClientX = (clientX: number): number => {
    const el = trackRef.current;
    if (!el || spanMs <= 0) return minStartMs;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0) return minStartMs;
    const ratio = clamp((clientX - rect.left) / rect.width, 0, 1);
    return Math.round(minStartMs + ratio * spanMs);
  };

  const applyStart = (next: number, seekVideo = false) => {
    const clamped = clamp(next, minStartMs, Math.max(minStartMs, effectiveEndMs - minSelectionMs));
    setStartMs(clamped);
    setPinnedPreview("start");
    setValidationError("");
    if (seekVideo) seekVideoToWallMs(clamped);
  };

  const applyEnd = (next: number, seekVideo = false) => {
    const clamped = clamp(next, Math.min(maxEndMs, effectiveStartMs + minSelectionMs), maxEndMs);
    setEndMs(clamped);
    setPinnedPreview("end");
    setValidationError("");
    if (seekVideo) seekVideoToWallMs(clamped);
  };

  const handleTrackPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!hasTimelineData || spanMs <= 0) return;
    if (e.button !== 0 && e.pointerType === "mouse") return;
    const target = e.target as HTMLElement | null;
    const handleAttr = target?.closest("[data-handle]")?.getAttribute("data-handle");

    // When zoomed in on touch, allow single-finger horizontal pan unless grabbing a handle directly.
    if (e.pointerType === "touch" && clampedZoom > 1 && handleAttr !== "start" && handleAttr !== "end") {
      return;
    }

    const ts = timeFromClientX(e.clientX);
    if (handleAttr === "start" || handleAttr === "end") {
      setActiveDrag(handleAttr);
      setHoverMs(null);
      e.currentTarget.setPointerCapture(e.pointerId);
      return;
    }

    // Clicking the track itself seeks the live video player when HLS is available; otherwise snaps nearest handle.
    if (hlsPlaylistUrl) {
      seekVideoToWallMs(ts);
      setHoverMs(null);
      return;
    }

    const distStart = Math.abs(ts - effectiveStartMs);
    const distEnd = Math.abs(ts - effectiveEndMs);
    const chosen = distStart <= distEnd ? "start" : "end";
    if (chosen === "start") applyStart(ts);
    else applyEnd(ts);
    setActiveDrag(chosen);
    setHoverMs(null);
    e.currentTarget.setPointerCapture(e.pointerId);
  };

  const handleTrackPointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!hasTimelineData || spanMs <= 0) return;
    const ts = timeFromClientX(e.clientX);
    if (activeDrag === "start") {
      applyStart(ts);
      return;
    }
    if (activeDrag === "end") {
      applyEnd(ts);
      return;
    }
    if (e.pointerType === "mouse") {
      setHoverMs(ts);
    }
  };

  const handleTrackPointerUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (activeDrag) {
      const released = activeDrag;
      setActiveDrag(null);
      seekVideoToWallMs(released === "start" ? effectiveStartMs : effectiveEndMs);
      try {
        e.currentTarget.releasePointerCapture(e.pointerId);
      } catch {
        // Pointer capture may already be released.
      }
    }
  };

  const handleHandleKeyDown = (which: "start" | "end", e: ReactKeyboardEvent<HTMLDivElement>) => {
    const step = e.shiftKey ? 30_000 : NUDGE_MS;
    if (e.key === "ArrowLeft" || e.key === "ArrowDown") {
      e.preventDefault();
      if (which === "start") applyStart(effectiveStartMs - step, true);
      else applyEnd(effectiveEndMs - step, true);
    } else if (e.key === "ArrowRight" || e.key === "ArrowUp") {
      e.preventDefault();
      if (which === "start") applyStart(effectiveStartMs + step, true);
      else applyEnd(effectiveEndMs + step, true);
    }
  };

  // Trackpad pinches arrive as many small steps, and mouse wheels as a few big ones.
  const handleViewportWheel = (e: WheelEvent) => {
    if ((!e.ctrlKey && !e.metaKey) || maxZoom <= 1) return;
    e.preventDefault();
    const deltaPx = e.deltaMode === WheelEvent.DOM_DELTA_PIXEL ? e.deltaY : e.deltaY * 16;
    const factor = Math.exp(-clamp(deltaPx, -50, 50) * 0.005);
    setZoomAnchored(clampedZoom * factor, timeFromClientX(e.clientX));
  };
  const wheelHandlerRef = useRef(handleViewportWheel);
  useLayoutEffect(() => {
    wheelHandlerRef.current = handleViewportWheel;
  });
  // React's onWheel is passive, so it cannot stop the browser from zooming the whole page.
  useEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const onWheel = (e: WheelEvent) => wheelHandlerRef.current(e);
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, [hasTimelineData]);

  const applyPreset = (durationMs: number) => {
    if (!hasTimelineData) return;
    const nextEnd = maxEndMs;
    const nextStart = Math.max(minStartMs, nextEnd - durationMs);
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPinnedPreview("start");
    setValidationError("");
    seekVideoToWallMs(nextStart);
    zoomToSelection(nextStart, nextEnd);
  };

  const handleSubmitExtract = async () => {
    setValidationError("");
    if (!hasTimelineData || effectiveEndMs <= effectiveStartMs) {
      setValidationError("Select a valid clip range before extracting.");
      return;
    }
    if (effectiveEndMs - effectiveStartMs > MAX_CLIP_MS) {
      setValidationError("Clips can be at most 4 hours long.");
      return;
    }
    const trimmedTitle = customTitle.trim();
    if (trimmedTitle.includes("<") || trimmedTitle.includes(">")) {
      setValidationError("Clip title cannot contain '<' or '>' characters.");
      return;
    }
    if (Array.from(trimmedTitle).length > 100) {
      setValidationError("Clip title must be 100 characters or fewer.");
      return;
    }
    const ok = await onExtract({
      startTime: new Date(effectiveStartMs).toISOString(),
      endTime: new Date(effectiveEndMs).toISOString(),
      title: trimmedTitle,
    });
    if (ok) {
      setCustomTitle("");
      lastAutoTitleRef.current = "";
    }
  };

  const startPct = spanMs > 0 ? ((effectiveStartMs - minStartMs) / spanMs) * 100 : 0;
  const endPct = spanMs > 0 ? ((effectiveEndMs - minStartMs) / spanMs) * 100 : 100;
  const playheadPct =
    spanMs > 0 ? clamp(((effectivePlayheadMs - minStartMs) / spanMs) * 100, 0, 100) : 0;
  const hoverPct = hoverMs !== null && spanMs > 0 ? ((hoverMs - minStartMs) / spanMs) * 100 : null;
  const visibleViewSec = spanMs > 0 ? spanMs / clampedZoom / 1000 : 0;
  const selectSong = (song: {
    startMs: number;
    endMs: number;
    seekMs: number;
    clipTitle: string;
  }) => {
    const nextStart = song.startMs;
    const nextEnd = Math.min(maxEndMs, Math.max(song.endMs, nextStart + minSelectionMs));
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPinnedPreview("start");
    setValidationError("");
    if (
      song.clipTitle &&
      (customTitle.trim() === "" || customTitle === lastAutoTitleRef.current)
    ) {
      setCustomTitle(song.clipTitle);
      lastAutoTitleRef.current = song.clipTitle;
    }
    seekVideoToWallMs(song.seekMs);
    zoomToSelection(nextStart, nextEnd);
  };
  const songsInTimeline = useMemo(
    () =>
      sideLanes
        .flatMap((lane) =>
          lane.songs.map((song) => ({
            laneLabel: lane.label,
            song,
            title: song.title,
            chart: song.chart,
            playerLabel: song.playerLabel,
            plate: song.plate,
            outcome: song.songOutcome,
            pillLabel: song.pillLabel,
            isMe: song.isMe,
          })),
        )
        .sort((a, b) => b.song.startMs - a.song.startMs),
    [sideLanes],
  );
  const songFilterActive = hasActiveSongFilter(songFilter);
  const filteredSongsInTimeline = useMemo(
    () => filterTimelineSongs(songsInTimeline, songFilter),
    [songsInTimeline, songFilter],
  );
  const hasMySongs = useMemo(() => songsInTimeline.some((s) => s.isMe), [songsInTimeline]);
  const hasSDCharts = useMemo(
    () => songsInTimeline.some((s) => /^[SD]\d/i.test(s.chart)),
    [songsInTimeline],
  );
  const hasSongOutcomes = useMemo(
    () => songsInTimeline.some((s) => s.outcome === "passed" || s.outcome === "failed"),
    [songsInTimeline],
  );
  const showSongFilterHeader = songsInTimeline.length > 1 || songFilterActive;

  const activePlayerKey = hoveredPlayerKey ?? selectedPlayerKey;
  const dvrPlayers = useMemo(() => summarizeDvrPlayers(sideLanes), [sideLanes]);
  const sessionsInTimeline = useMemo(() => buildDvrSessionList(sideLanes), [sideLanes]);
  const visibleSessions = useMemo(
    () => (sessionsOnlyMine ? sessionsInTimeline.filter((s) => s.isMe) : sessionsInTimeline),
    [sessionsInTimeline, sessionsOnlyMine],
  );
  const lanePlacements = useMemo(() => {
    const out: Record<
      1 | 2,
      {
        players: ReturnType<typeof computeLaneLabelPlacements>;
        songs: ReturnType<typeof computeLaneLabelPlacements>;
      }
    > = {
      1: { players: [], songs: [] },
      2: { players: [], songs: [] },
    };
    for (const lane of sideLanes) {
      out[lane.side] = {
        players: computeLaneLabelPlacements(
          lane.players.map((p) => ({
            leftPct: p.leftPct,
            widthPct: p.widthPct,
            displayLabel: p.shortLabel,
          })),
          innerTrackWidthPx,
        ),
        songs: computeLaneLabelPlacements(
          lane.songs.map((s) => ({
            leftPct: s.leftPct,
            widthPct: s.widthPct,
            displayLabel: s.pillLabel,
          })),
          innerTrackWidthPx,
        ),
      };
    }
    return out;
  }, [innerTrackWidthPx, sideLanes]);

  const hudTsMs = showScrubOverlay ? previewTsMs : effectivePlayheadMs;
  const hudContext = useMemo(
    () => findActiveTimelineContext(hudTsMs, sideLanes),
    [hudTsMs, sideLanes],
  );
  const hoverTrackContext = useMemo(
    () => (hoverMs !== null && videoPlaying ? findActiveTimelineContext(hoverMs, sideLanes) : null),
    [hoverMs, sideLanes, videoPlaying],
  );

  const computePillAnchorX = (el: HTMLElement): number => {
    const wrapRect = editorWrapRef.current?.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    if (!wrapRect) return 0;
    return rect.left + rect.width / 2 - wrapRect.left;
  };

  const hoveredCardDetails = useMemo(() => {
    if (!hoveredPill) return null;
    for (const lane of sideLanes) {
      if (hoveredPill.kind === "player") {
        const ann = lane.players.find((p) => p.key === hoveredPill.key);
        if (!ann) continue;
        const color = getPlayerColor({
          label: ann.label,
          mapped: ann.anyMapped,
          isMe: ann.isMe,
          basicMode: ann.basicMode,
        });
        const dur = formatSpanDuration((ann.endMs - ann.startMs) / 1000);
        const startStr = formatClockTime(ann.startMs, timezone, false);
        const endStr = formatClockTime(ann.endMs, timezone, false);
        return {
          title: ann.label,
          badge: ann.isMe ? "You" : !ann.anyMapped && !ann.basicMode ? "Unlinked" : undefined,
          subtitle: `${lane.label} · ${startStr}–${endStr}${dur ? ` · ${dur}` : ""}`,
          detail: "Click to select set",
          dotClass: color.dot,
          anchorX: hoveredPill.anchorX,
        };
      }
      const song = lane.songs.find((s) => s.key === hoveredPill.key);
      if (!song) continue;
      const dur = formatSpanDuration((song.endMs - song.startMs) / 1000);
      const startStr = formatClockTime(song.startMs, timezone, false);
      const endStr = formatClockTime(song.endMs, timezone, false);
      return {
        title: song.title || song.pillLabel,
        badge: undefined as string | undefined,
        subtitle: `${lane.label} · ${startStr}–${endStr}${dur ? ` · ${dur}` : ""}`,
        detail: song.tooltip,
        dotClass: song.isMe ? "bg-sky-400" : "bg-amber-400",
        anchorX: hoveredPill.anchorX,
      };
    }
    return null;
  }, [hoveredPill, sideLanes, timezone]);

  const formatHudContextLabel = (ctx: ReturnType<typeof findActiveTimelineContext>) => {
    if (ctx.basicModeBoth) return "Basic Mode";
    const parts: string[] = [];
    if (ctx.p1) {
      const pName = ctx.p1.player?.shortLabel;
      const sName = ctx.p1.song?.title || ctx.p1.song?.pillLabel;
      if (pName && sName && !ctx.p2) parts.push(`P1 ${pName} · ${sName}`);
      else if (pName) parts.push(`P1 ${pName}`);
      else if (sName) parts.push(`P1 ${sName}`);
    }
    if (ctx.p2) {
      const pName = ctx.p2.player?.shortLabel;
      const sName = ctx.p2.song?.title || ctx.p2.song?.pillLabel;
      if (pName && sName && !ctx.p1) parts.push(`P2 ${pName} · ${sName}`);
      else if (pName) parts.push(`P2 ${pName}`);
      else if (sName) parts.push(`P2 ${sName}`);
    }
    return parts.join(" · ");
  };

  const selectRange = (rangeStartMs: number, rangeEndMs: number) => {
    const nextStart = rangeStartMs;
    const nextEnd = Math.min(maxEndMs, Math.max(rangeEndMs, nextStart + minSelectionMs));
    setStartMs(nextStart);
    setEndMs(nextEnd);
    setPinnedPreview("start");
    setValidationError("");
    seekVideoToWallMs(nextStart);
    zoomToSelection(nextStart, nextEnd);
  };

  return (
    <div className="space-y-4">
      {/* Header row */}
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        <p className="text-xs text-muted">
          Keeps the last {cab.dvr_retention_hours || 6}h
          {cab.low_bitrate_preview ? " · 720p preview" : ""}
        </p>

        <div className="flex flex-wrap items-center gap-2">
          {hlsPlaylistUrl ? (
            <button
              type="button"
              onClick={() => {
                const liveTarget = Math.max(minStartMs, maxEndMs - 4000);
                seekVideoToWallMs(liveTarget, true);
                if (clampedZoom > 1) {
                  window.requestAnimationFrame(() => scrollToTimestamp(maxEndMs, "end"));
                }
              }}
              className="pointer-coarse:min-h-11 rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-ink transition hover:border-border-strong hover:bg-elevated"
            >
              Jump to live
            </button>
          ) : null}

          <button
            type="button"
            disabled={loading}
            onClick={onRefresh}
            className="pointer-coarse:min-h-11 rounded-xl border border-border bg-bg px-3 py-1.5 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink disabled:cursor-not-allowed disabled:opacity-50"
          >
            {loading ? "Refreshing…" : "Refresh"}
          </button>
        </div>
      </div>

      {/* Live recording error banner */}
      {cab.recording_error ? (
        <div
          role="alert"
          className="rounded-xl border border-warn/40 bg-warn/12 px-3.5 py-2.5 text-xs leading-relaxed text-amber-200"
        >
          <strong className="font-semibold">Cabinet recording warning:</strong> {cab.recording_error}
        </div>
      ) : null}

      {!hasTimelineData ? (
        <div className="rounded-2xl border border-dashed border-border-strong bg-bg/60 px-5 py-10 text-center">
          <div className="text-sm font-semibold text-ink">
            {loading ? "Loading live DVR timeline…" : "Waiting for live DVR footage"}
          </div>
          <p className="mx-auto mt-1.5 max-w-md text-xs leading-relaxed text-muted">
            {loading
              ? "Connecting to the cabinet timeline."
              : "Live video preview segments appear automatically within seconds once OBS starts recording."}
          </p>
        </div>
      ) : (
        <div className="space-y-4">
          {/* Playable 16:9 Live HLS video viewport with instant filmstrip drag-scrub overlay */}
          <div className="overflow-hidden rounded-2xl border border-border-strong bg-black shadow-inner">
            <div className="relative aspect-video w-full overflow-hidden bg-black">
              {hlsPlaylistUrl ? (
                <video
                  ref={videoRef}
                  controls
                  muted={videoMuted}
                  playsInline
                  preload="metadata"
                  onVolumeChange={(e) => {
                    setVideoMuted(e.currentTarget.muted);
                  }}
                  onPlay={() => {
                    setVideoPlaying(true);
                    if (document.visibilityState === "visible") {
                      resumeHlsLoading();
                    }
                  }}
                  onPlaying={() => {
                    setVideoPlaying(true);
                    setHlsError("");
                    hlsFatalErrorRef.current = false;
                    videoStalledRef.current = false;
                    manifestRetryCountRef.current = 0;
                    scheduleHealthyReset();
                  }}
                  onPause={() => {
                    setVideoPlaying(false);
                    clearHealthyTimer();
                    pauseHlsLoading();
                  }}
                  onEnded={() => {
                    setVideoPlaying(false);
                    videoStalledRef.current = true;
                    clearHealthyTimer();
                    pauseHlsLoading();
                  }}
                  onStalled={() => {
                    videoStalledRef.current = true;
                  }}
                  onError={() => {
                    clearHealthyTimer();
                    hlsFatalErrorRef.current = true;
                    if (!hlsRef.current) {
                      setHlsError("Unable to play live preview stream.");
                    }
                  }}
                  onTimeUpdate={(e) => {
                    if (activeDrag) return;
                    const wall = videoTimeToWallClock(
                      e.currentTarget,
                      hlsRef.current,
                      hlsGensRef.current,
                    );
                    if (wall !== null) setPlayheadMs(wall);
                  }}
                  className="h-full w-full bg-black object-contain"
                />
              ) : previewSprite ? (
                <div
                  role="img"
                  aria-label={`${previewLabel} frame at ${formatClockTime(previewTsMs, timezone, true)}`}
                  className="h-full w-full"
                  style={previewSprite}
                />
              ) : (
                <div className="flex h-full w-full items-center justify-center px-4 text-center text-xs text-muted">
                  Live video preview warming up…
                </div>
              )}

              {/* Instant filmstrip overlay while dragging handles or hovering paused video */}
              {hlsPlaylistUrl && showScrubOverlay && previewSprite ? (
                <div
                  aria-hidden="true"
                  className="pointer-events-none absolute inset-0 bg-black"
                  style={previewSprite}
                />
              ) : null}

              {hlsError ? (
                <div className="pointer-events-none absolute inset-x-3 top-11 flex justify-center">
                  <div className="pointer-events-auto inline-flex items-center gap-2 rounded-lg border border-warn/45 bg-black/85 px-3 py-1 text-xs font-medium text-amber-200 backdrop-blur-xs">
                    <span>{hlsError}</span>
                    <button
                      type="button"
                      onClick={handleRetryHls}
                      className="min-h-6 pointer-coarse:min-h-11 rounded border border-amber-300/45 bg-amber-500/20 px-2 py-0.5 text-[11px] font-semibold text-amber-100 transition hover:bg-amber-500/35"
                    >
                      Retry
                    </button>
                  </div>
                </div>
              ) : null}

              <div className="pointer-events-none absolute top-2.5 left-2.5 right-2.5 flex flex-wrap items-center gap-1.5">
                {showScrubOverlay ? (
                  <span
                    className={`rounded-md border px-2 py-0.5 text-[11px] font-semibold backdrop-blur-xs ${
                      previewMode === "start"
                        ? "border-indigo-400/50 bg-indigo-950/80 text-indigo-100"
                        : previewMode === "end"
                          ? "border-emerald-400/50 bg-emerald-950/80 text-emerald-100"
                          : "border-white/20 bg-black/75 text-ink"
                    }`}
                  >
                    {previewLabel} · {formatClockTime(previewTsMs, timezone, true)}
                  </span>
                ) : (
                  <span className="rounded-md border border-white/15 bg-black/70 px-2 py-0.5 font-mono text-[11px] font-semibold text-ink backdrop-blur-xs">
                    {formatClockTime(effectivePlayheadMs, timezone, true)}
                  </span>
                )}
                {hudContext.basicModeBoth || hudContext.p1 || hudContext.p2 ? (
                  <span className="inline-flex max-w-full items-center gap-1.5 truncate rounded-md border border-white/15 bg-black/70 px-2 py-0.5 text-[11px] font-medium text-ink/95 backdrop-blur-xs">
                    {hudContext.basicModeBoth ? (
                      <span className="truncate text-muted">Basic Mode</span>
                    ) : (
                      <>
                        {hudContext.p1 ? (
                          <span className="inline-flex min-w-0 items-center gap-1">
                            <span className="font-mono text-[10px] text-subtle">P1</span>
                            {hudContext.p1.player ? (
                              <span
                                className={`h-1.5 w-1.5 shrink-0 rounded-full ${
                                  getPlayerColor({
                                    label: hudContext.p1.player.label,
                                    mapped: hudContext.p1.player.anyMapped,
                                    isMe: hudContext.p1.player.isMe,
                                    basicMode: hudContext.p1.player.basicMode,
                                  }).dot
                                }`}
                                aria-hidden="true"
                              />
                            ) : null}
                            <span className="truncate">
                              {hudContext.p1.player?.shortLabel ?? ""}
                              {!hudContext.p2 && hudContext.p1.song
                                ? `${hudContext.p1.player ? " · " : ""}${hudContext.p1.song.title || hudContext.p1.song.pillLabel}`
                                : ""}
                            </span>
                          </span>
                        ) : null}
                        {hudContext.p1 && hudContext.p2 ? (
                          <span className="text-subtle" aria-hidden="true">
                            ·
                          </span>
                        ) : null}
                        {hudContext.p2 ? (
                          <span className="inline-flex min-w-0 items-center gap-1">
                            <span className="font-mono text-[10px] text-subtle">P2</span>
                            {hudContext.p2.player ? (
                              <span
                                className={`h-1.5 w-1.5 shrink-0 rounded-full ${
                                  getPlayerColor({
                                    label: hudContext.p2.player.label,
                                    mapped: hudContext.p2.player.anyMapped,
                                    isMe: hudContext.p2.player.isMe,
                                    basicMode: hudContext.p2.player.basicMode,
                                  }).dot
                                }`}
                                aria-hidden="true"
                              />
                            ) : null}
                            <span className="truncate">
                              {hudContext.p2.player?.shortLabel ?? ""}
                              {!hudContext.p1 && hudContext.p2.song
                                ? `${hudContext.p2.player ? " · " : ""}${hudContext.p2.song.title || hudContext.p2.song.pillLabel}`
                                : ""}
                            </span>
                          </span>
                        ) : null}
                      </>
                    )}
                  </span>
                ) : null}
                {showScrubOverlay && previewMatch?.inGap ? (
                  <span className="rounded-md border border-warn/45 bg-black/80 px-2 py-0.5 text-[11px] font-medium text-amber-200 backdrop-blur-xs">
                    Nearest frame (gap)
                  </span>
                ) : null}
              </div>
            </div>

            {hlsPlaylistUrl ? (
              <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border/80 bg-surface/90 px-3 py-2 text-xs">
                <div className="flex flex-wrap items-center gap-1.5">
                  <button
                    type="button"
                    onClick={() => {
                      const video = videoRef.current;
                      const wall = video
                        ? videoTimeToWallClock(video, hlsRef.current, hlsGensRef.current)
                        : null;
                      applyStart(wall ?? effectivePlayheadMs);
                    }}
                    className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-indigo-400/40 bg-indigo-500/15 px-2.5 py-1 font-semibold text-indigo-100 transition hover:bg-indigo-500/25"
                  >
                    Set Start Here
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      const video = videoRef.current;
                      const wall = video
                        ? videoTimeToWallClock(video, hlsRef.current, hlsGensRef.current)
                        : null;
                      applyEnd(wall ?? effectivePlayheadMs);
                    }}
                    className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-emerald-400/40 bg-emerald-500/15 px-2.5 py-1 font-semibold text-emerald-100 transition hover:bg-emerald-500/25"
                  >
                    Set End Here
                  </button>
                </div>
                <span className="font-mono text-[11px] text-muted">
                  Playhead: {formatClockTime(effectivePlayheadMs, timezone, true)}
                </span>
              </div>
            ) : null}
          </div>

          {/* Quick Start/End thumbnail focus toggle */}
          <div className="grid grid-cols-2 gap-2.5">
            <button
              type="button"
              onClick={() => {
                setHoverMs(null);
                setPinnedPreview("start");
                seekVideoToWallMs(effectiveStartMs);
              }}
              className={`flex items-center gap-2.5 rounded-xl border p-2 text-left transition ${
                previewMode === "start"
                  ? "border-indigo-400/70 bg-indigo-500/12"
                  : "border-border bg-bg/60 hover:border-border-strong"
              }`}
            >
              <div
                className="aspect-video w-16 shrink-0 overflow-hidden rounded-md border border-white/10 bg-black sm:w-20"
                style={startSprite || undefined}
              />
              <div className="min-w-0">
                <div className="text-[11px] font-semibold uppercase tracking-wide text-indigo-300">
                  Start
                </div>
                <div className="truncate font-mono text-xs font-medium text-ink">
                  {formatClockTime(effectiveStartMs, timezone, true)}
                </div>
              </div>
            </button>

            <button
              type="button"
              onClick={() => {
                setHoverMs(null);
                setPinnedPreview("end");
                seekVideoToWallMs(effectiveEndMs);
              }}
              className={`flex items-center gap-2.5 rounded-xl border p-2 text-left transition ${
                previewMode === "end"
                  ? "border-emerald-400/70 bg-emerald-500/12"
                  : "border-border bg-bg/60 hover:border-border-strong"
              }`}
            >
              <div
                className="aspect-video w-16 shrink-0 overflow-hidden rounded-md border border-white/10 bg-black sm:w-20"
                style={endSprite || undefined}
              />
              <div className="min-w-0">
                <div className="text-[11px] font-semibold uppercase tracking-wide text-emerald-300">
                  End
                </div>
                <div className="truncate font-mono text-xs font-medium text-ink">
                  {formatClockTime(effectiveEndMs, timezone, true)}
                </div>
              </div>
            </button>
          </div>

          {/* YouTube-Studio-style zoomable dual-lane scrubber (audio waveform + inline thumbnail filmstrip) */}
          <div className="space-y-2 pt-1">
            {/* Compact zoom toolbar */}
            <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-mono text-ink/90">
                  {clampedZoom <= 1
                    ? `Full ${formatSpanDuration(spanMs / 1000)}`
                    : `Zoom ${clampedZoom.toFixed(clampedZoom % 1 === 0 ? 0 : 1)}× · ~${formatSpanDuration(visibleViewSec)} view`}
                </span>
                {clampedZoom > 1 ? (
                  <button
                    type="button"
                    onClick={() => setZoomAnchored(1)}
                    className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-border bg-bg px-2 py-0.5 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink"
                  >
                    Reset
                  </button>
                ) : null}
                {maxZoom > 1 ? (
                  <button
                    type="button"
                    onClick={() => zoomToSelection(effectiveStartMs, effectiveEndMs)}
                    title="Zoom so selected range fills ~50% of the view"
                    className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-border bg-bg px-2 py-0.5 text-[11px] font-medium text-muted transition hover:border-border-strong hover:text-ink"
                  >
                    Auto
                  </button>
                ) : null}
                {mySets.length > 0 ? (
                  <button
                    type="button"
                    onClick={() => {
                      const idx = mySetCursor % mySets.length;
                      const target = mySets[idx];
                      setMySetCursor((idx + 1) % mySets.length);
                      const nextStart = target.startMs;
                      const nextEnd = Math.min(maxEndMs, Math.max(target.endMs, nextStart + minSelectionMs));
                      setStartMs(nextStart);
                      setEndMs(nextEnd);
                      setPinnedPreview("start");
                      setValidationError("");
                      seekVideoToWallMs(nextStart);
                      zoomToSelection(nextStart, nextEnd);
                    }}
                    className="min-h-6 pointer-coarse:min-h-11 rounded-md border border-indigo-400/50 bg-indigo-500/15 px-2 py-0.5 text-[11px] font-semibold text-indigo-200 transition hover:bg-indigo-500/25"
                  >
                    My Sets ({mySets.length})
                  </button>
                ) : null}
              </div>

              {maxZoom > 1 ? (
                <div role="group" aria-label="Show last" className="flex flex-wrap items-center gap-1.5">
                  <span className="mr-0.5 font-medium">Show last:</span>
                  {ZOOM_WINDOWS.map(({ label, ms }) => {
                    const active = Math.abs(spanMs / clampedZoom - ms) < ms * 0.05 && maxScrollLeft - effectiveScrollLeft < 2;
                    return (
                      <button
                        key={label}
                        type="button"
                        aria-pressed={active}
                        onClick={() => showLast(ms)}
                        className={`h-6 pointer-coarse:h-11 pointer-coarse:min-w-11 rounded-md border px-2 text-[11px] font-medium transition ${
                          active
                            ? "border-indigo-400/60 bg-indigo-500/20 text-indigo-100"
                            : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
                        }`}
                      >
                        {label}
                      </button>
                    );
                  })}
                </div>
              ) : null}
            </div>

            {/* Player highlight & jump chips strip */}
            {dvrPlayers.length > 0 ? (
              <div
                role="group"
                aria-label="Jump to or highlight player sets"
                className="flex items-center gap-1.5 overflow-x-auto pb-0.5 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
              >
                {dvrPlayers.map((player) => {
                  const color = getPlayerColor({
                    label: player.label,
                    mapped: player.mapped,
                    isMe: player.isMe,
                    basicMode: player.basicMode,
                  });
                  const isActive = selectedPlayerKey === player.key;
                  const countLabel = isActive
                    ? `${(playerCursor % player.sets.length) + 1}/${player.sets.length}`
                    : `${player.sets.length}`;
                  return (
                    <button
                      key={player.key}
                      type="button"
                      aria-pressed={isActive}
                      onPointerEnter={(e) => {
                        if (e.pointerType === "touch") return;
                        setHoveredPlayerKey(player.key);
                      }}
                      onPointerLeave={(e) => {
                        if (e.pointerType === "touch") return;
                        setHoveredPlayerKey((prev) => (prev === player.key ? null : prev));
                      }}
                      onFocus={() => setHoveredPlayerKey(player.key)}
                      onBlur={() =>
                        setHoveredPlayerKey((prev) => (prev === player.key ? null : prev))
                      }
                      onClick={() => {
                        const nextIdx =
                          selectedPlayerKey === player.key
                            ? (playerCursor + 1) % player.sets.length
                            : 0;
                        const target = player.sets[nextIdx];
                        setSelectedPlayerKey(player.key);
                        setPlayerCursor(nextIdx);
                        if (target) {
                          selectRange(target.startMs, target.endMs);
                        }
                      }}
                      className={`inline-flex min-h-6 pointer-coarse:min-h-9 shrink-0 cursor-pointer items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium transition ${
                        isActive ? color.chipActive : color.chipIdle
                      }`}
                    >
                      <span
                        className={`h-1.5 w-1.5 shrink-0 rounded-full ${color.dot}`}
                        aria-hidden="true"
                      />
                      <span className="max-w-[140px] truncate">{player.shortLabel}</span>
                      <span className="font-mono text-[10px] opacity-75">({countLabel})</span>
                    </button>
                  );
                })}
                {selectedPlayerKey ? (
                  <button
                    type="button"
                    onClick={() => {
                      setSelectedPlayerKey(null);
                      setPlayerCursor(0);
                    }}
                    className="min-h-6 pointer-coarse:min-h-9 shrink-0 cursor-pointer rounded-full border border-border-strong bg-elevated px-2.5 py-0.5 text-[11px] font-medium text-ink transition hover:bg-border"
                  >
                    All
                  </button>
                ) : null}
              </div>
            ) : null}

            {/* Dual-lane editor container: fixed left icon rail + scrollable zoomed track */}
            <div ref={editorWrapRef} className="relative">
              {hoveredCardDetails ? (
                <TimelineHoverCard
                  anchorX={hoveredCardDetails.anchorX}
                  containerWidth={editorWidthPx}
                  title={hoveredCardDetails.title}
                  badge={hoveredCardDetails.badge}
                  subtitle={hoveredCardDetails.subtitle}
                  detail={hoveredCardDetails.detail}
                  dotClass={hoveredCardDetails.dotClass}
                />
              ) : hoverMs !== null && videoPlaying && hoverPct !== null && hoverTrackContext ? (
                <TimelineHoverCard
                  anchorX={(hoverPct / 100) * innerTrackWidthPx - effectiveScrollLeft + 32}
                  containerWidth={editorWidthPx}
                  title={formatClockTime(hoverMs, timezone, true)}
                  subtitle={formatHudContextLabel(hoverTrackContext) || "Timeline preview"}
                />
              ) : null}

            <div className="flex overflow-hidden rounded-xl border border-border-strong bg-bg shadow-inner">
              {/* Left fixed lane icon rail */}
              <div
                aria-hidden="true"
                className="flex w-8 shrink-0 flex-col border-r border-border bg-surface/70 select-none"
              >
                <div className="h-5 border-b border-border/60" />
                {sideLanes.map((lane) => {
                  const hasSongs = lane.songs.length > 0;
                  return (
                    <div
                      key={`rail-${lane.side}`}
                      className={`flex ${hasSongs ? "h-12" : "h-7"} items-center justify-center border-b border-border/60 font-mono text-[10px] font-bold tracking-tight text-muted`}
                      title={`${lane.label} player & song annotations`}
                    >
                      {lane.label}
                    </div>
                  );
                })}
                <div
                  className="flex h-12 items-center justify-center border-b border-border/60 text-subtle"
                  title="Audio waveform"
                >
                  <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                    <path d="M9 18V5l12-2v13" strokeLinecap="round" strokeLinejoin="round" />
                    <circle cx="6" cy="18" r="3" />
                    <circle cx="18" cy="16" r="3" />
                  </svg>
                </div>
                <div
                  className="flex h-11 items-center justify-center text-subtle"
                  title="Video thumbnails"
                >
                  <svg className="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                    <rect x="2" y="6" width="14" height="12" rx="2" />
                    <path d="M16 10l6-3v10l-6-3v-4z" strokeLinejoin="round" />
                  </svg>
                </div>
              </div>

              {/* Scrollable timeline viewport */}
              <div
                ref={scrollRef}
                onScroll={(e) => setScrollLeft(Math.round(e.currentTarget.scrollLeft))}
                className={`min-w-0 flex-1 overflow-x-auto overflow-y-hidden ${clampedZoom > 1 ? "touch-pan-x" : ""}`}
              >
                <div
                  style={{ width: `${clampedZoom * 100}%` }}
                  className="min-w-full select-none"
                >
                  {/* Adaptive time axis ruler */}
                  <div className="relative h-5 border-b border-border/60 bg-bg/90 font-mono text-[10px] text-subtle">
                    {rulerTicks.map((tick) => (
                      <div
                        key={tick.ts}
                        className="pointer-events-none absolute top-0 bottom-0 flex items-center"
                        style={{ left: `${tick.pct}%` }}
                      >
                        <span className="h-2 w-px bg-border-strong" aria-hidden="true" />
                        <span className="ml-1 whitespace-nowrap">
                          {formatClockTime(tick.ts, timezone, false)}
                        </span>
                      </div>
                    ))}
                  </div>

                  {/* Per-side P1 / P2 bands (player row on top, song/score row underneath) */}
                  {sideLanes.map((lane) => {
                    const hasSongs = lane.songs.length > 0;
                    const playerRowH = hasSongs ? "h-6" : "h-7";
                    const pPlacements = lanePlacements[lane.side].players;
                    const sPlacements = lanePlacements[lane.side].songs;
                    return (
                      <div
                        key={`lane-${lane.side}`}
                        className={`${hasSongs ? "h-12" : "h-7"} flex flex-col border-b border-border/60 bg-surface/40`}
                      >
                        <div className={`relative ${playerRowH}`}>
                          {lane.players.map((ann, idx) => {
                            const color = getPlayerColor({
                              label: ann.label,
                              mapped: ann.anyMapped,
                              isMe: ann.isMe,
                              basicMode: ann.basicMode,
                            });
                            const placement = pPlacements[idx];
                            const isHovered =
                              hoveredPill?.kind === "player" && hoveredPill.key === ann.key;
                            const isPeeked =
                              isHovered && Boolean(placement) && placement.mode !== "inside";
                            const dimmed =
                              Boolean(activePlayerKey) && activePlayerKey !== ann.colorKey;
                            const emphasized =
                              Boolean(activePlayerKey) && activePlayerKey === ann.colorKey;
                            const padClass = isPeeked
                              ? "px-1.5"
                              : placement?.mode === "inside-tight"
                                ? "px-0.5"
                                : placement?.mode === "inside"
                                  ? "px-1.5"
                                  : "px-0";
                            const showInside =
                              isPeeked ||
                              placement?.mode === "inside" ||
                              placement?.mode === "inside-tight";
                            const pillStyle =
                              isPeeked && placement
                                ? placement.peekAnchor === "right"
                                  ? {
                                      right: `${Math.max(0, 100 - (ann.leftPct + ann.widthPct))}%`,
                                      left: "auto",
                                      width: "auto",
                                      minWidth: `${ann.widthPct}%`,
                                      maxWidth: "200px",
                                    }
                                  : {
                                      left: `${ann.leftPct}%`,
                                      width: "auto",
                                      minWidth: `${ann.widthPct}%`,
                                      maxWidth: "200px",
                                    }
                                : { left: `${ann.leftPct}%`, width: `${ann.widthPct}%` };
                            const ariaLabel = `${lane.label} · ${ann.label} (${formatClockTime(ann.startMs, timezone, false)}–${formatClockTime(ann.endMs, timezone, false)}) — click to select`;
                            return (
                              <div key={ann.key} className="contents">
                                <button
                                  type="button"
                                  aria-label={ariaLabel}
                                  onPointerEnter={(e) => {
                                    if (e.pointerType === "touch") return;
                                    setHoveredPill({
                                      kind: "player",
                                      key: ann.key,
                                      anchorX: computePillAnchorX(e.currentTarget),
                                    });
                                  }}
                                  onPointerLeave={(e) => {
                                    if (e.pointerType === "touch") return;
                                    setHoveredPill((prev) =>
                                      prev?.kind === "player" && prev.key === ann.key
                                        ? null
                                        : prev,
                                    );
                                  }}
                                  onFocus={(e) => {
                                    setHoveredPill({
                                      kind: "player",
                                      key: ann.key,
                                      anchorX: computePillAnchorX(e.currentTarget),
                                    });
                                  }}
                                  onBlur={() => {
                                    setHoveredPill((prev) =>
                                      prev?.kind === "player" && prev.key === ann.key
                                        ? null
                                        : prev,
                                    );
                                  }}
                                  onClick={() => selectRange(ann.startMs, ann.endMs)}
                                  style={pillStyle}
                                  className={`absolute top-0.5 bottom-0.5 flex min-w-1 items-center rounded-md border text-[10px] font-semibold whitespace-nowrap transition-opacity ${padClass} ${
                                    isPeeked
                                      ? `z-20 overflow-hidden shadow-md shadow-black/60 ${color.barPeek}`
                                      : `overflow-clip ${color.bar} ${color.barHover}`
                                  } ${dimmed ? "opacity-25" : ""} ${
                                    emphasized ? "brightness-115 ring-1 ring-white/80" : ""
                                  } focus:outline-none focus-visible:ring-1 focus-visible:ring-white`}
                                >
                                  {showInside ? (
                                    <span
                                      className={
                                        isPeeked
                                          ? "whitespace-nowrap"
                                          : "sticky left-0 max-w-full truncate"
                                      }
                                    >
                                      {ann.shortLabel}
                                    </span>
                                  ) : null}
                                </button>
                                {!isPeeked &&
                                placement &&
                                (placement.mode === "outside-right" ||
                                  placement.mode === "outside-left") ? (
                                  <span
                                    aria-hidden="true"
                                    className={`pointer-events-none absolute top-1/2 -translate-y-1/2 truncate text-[10px] font-semibold leading-none transition-opacity ${color.spillText} ${
                                      dimmed ? "opacity-25" : ""
                                    }`}
                                    style={
                                      placement.mode === "outside-right"
                                        ? {
                                            left: `calc(${ann.leftPct + ann.widthPct}% + 4px)`,
                                            maxWidth: `${placement.maxWidthPx}px`,
                                          }
                                        : {
                                            right: `calc(${Math.max(0, 100 - ann.leftPct)}% + 4px)`,
                                            maxWidth: `${placement.maxWidthPx}px`,
                                          }
                                    }
                                  >
                                    {ann.shortLabel}
                                  </span>
                                ) : null}
                              </div>
                            );
                          })}
                        </div>
                        {hasSongs ? (
                          <div className="relative h-6 bg-bg/45">
                            {lane.songs.map((song, idx) => {
                              const placement = sPlacements[idx];
                              const isHovered =
                                hoveredPill?.kind === "song" && hoveredPill.key === song.key;
                              const isPeeked =
                                isHovered && Boolean(placement) && placement.mode !== "inside";
                              const dimmed =
                                Boolean(activePlayerKey) &&
                                activePlayerKey !== song.playerColorKey;
                              const cls = isPeeked
                                ? song.isMe
                                  ? "border-sky-400 bg-[#10263a] text-sky-50"
                                  : "border-amber-400 bg-[#2a1f0e] text-amber-50"
                                : song.isMe
                                  ? "border-sky-400/65 bg-sky-500/25 text-sky-100 hover:bg-sky-500/35"
                                  : "border-amber-400/45 bg-amber-500/15 text-amber-100 hover:bg-amber-500/25";
                              const padClass = isPeeked
                                ? "px-1.5"
                                : placement?.mode === "inside-tight"
                                  ? "px-0.5"
                                  : placement?.mode === "inside"
                                    ? "px-1.5"
                                    : "px-0";
                              const showInside =
                                isPeeked ||
                                placement?.mode === "inside" ||
                                placement?.mode === "inside-tight";
                              const pillStyle =
                                isPeeked && placement
                                  ? placement.peekAnchor === "right"
                                    ? {
                                        right: `${Math.max(0, 100 - (song.leftPct + song.widthPct))}%`,
                                        left: "auto",
                                        width: "auto",
                                        minWidth: `${song.widthPct}%`,
                                        maxWidth: "200px",
                                      }
                                    : {
                                        left: `${song.leftPct}%`,
                                        width: "auto",
                                        minWidth: `${song.widthPct}%`,
                                        maxWidth: "200px",
                                      }
                                  : { left: `${song.leftPct}%`, width: `${song.widthPct}%` };
                              const ariaLabel = `${lane.label} · ${song.tooltip} (${formatClockTime(song.startMs, timezone, false)}–${formatClockTime(song.endMs, timezone, false)}) — click to select & fill title`;
                              return (
                                <div key={song.key} className="contents">
                                  <button
                                    type="button"
                                    aria-label={ariaLabel}
                                    onPointerEnter={(e) => {
                                      if (e.pointerType === "touch") return;
                                      setHoveredPill({
                                        kind: "song",
                                        key: song.key,
                                        anchorX: computePillAnchorX(e.currentTarget),
                                      });
                                    }}
                                    onPointerLeave={(e) => {
                                      if (e.pointerType === "touch") return;
                                      setHoveredPill((prev) =>
                                        prev?.kind === "song" && prev.key === song.key
                                          ? null
                                          : prev,
                                      );
                                    }}
                                    onFocus={(e) => {
                                      setHoveredPill({
                                        kind: "song",
                                        key: song.key,
                                        anchorX: computePillAnchorX(e.currentTarget),
                                      });
                                    }}
                                    onBlur={() => {
                                      setHoveredPill((prev) =>
                                        prev?.kind === "song" && prev.key === song.key
                                          ? null
                                          : prev,
                                      );
                                    }}
                                    onClick={() => selectSong(song)}
                                    style={pillStyle}
                                    className={`absolute top-0.5 bottom-0.5 flex min-w-1 items-center rounded-md border text-[10px] font-medium whitespace-nowrap transition-opacity ${padClass} ${
                                      isPeeked
                                        ? "z-20 overflow-hidden shadow-md shadow-black/60"
                                        : "overflow-clip"
                                    } ${cls} ${dimmed ? "opacity-25" : ""} focus:outline-none focus-visible:ring-1 focus-visible:ring-white`}
                                  >
                                    {showInside ? (
                                      <span
                                        className={
                                          isPeeked
                                            ? "whitespace-nowrap"
                                            : "sticky left-0 max-w-full truncate"
                                        }
                                      >
                                        {song.pillLabel}
                                      </span>
                                    ) : null}
                                  </button>
                                  {!isPeeked &&
                                  placement &&
                                  (placement.mode === "outside-right" ||
                                    placement.mode === "outside-left") ? (
                                    <span
                                      aria-hidden="true"
                                      className={`pointer-events-none absolute top-1/2 -translate-y-1/2 truncate text-[10px] font-medium leading-none transition-opacity ${
                                        song.isMe ? "text-sky-200" : "text-amber-200"
                                      } ${dimmed ? "opacity-25" : ""}`}
                                      style={
                                        placement.mode === "outside-right"
                                          ? {
                                              left: `calc(${song.leftPct + song.widthPct}% + 4px)`,
                                              maxWidth: `${placement.maxWidthPx}px`,
                                            }
                                          : {
                                              right: `calc(${Math.max(0, 100 - song.leftPct)}% + 4px)`,
                                              maxWidth: `${placement.maxWidthPx}px`,
                                            }
                                      }
                                    >
                                      {song.pillLabel}
                                    </span>
                                  ) : null}
                                </div>
                              );
                            })}
                          </div>
                        ) : null}
                      </div>
                    );
                  })}

                  {/* Interactive dual-lane track */}
                  <div
                    ref={trackRef}
                    role="group"
                    aria-label="DVR timeline range selector"
                    onPointerDown={handleTrackPointerDown}
                    onPointerMove={handleTrackPointerMove}
                    onPointerUp={handleTrackPointerUp}
                    onPointerCancel={handleTrackPointerUp}
                    onPointerLeave={() => {
                      if (!activeDrag) setHoverMs(null);
                    }}
                    className={`relative cursor-crosshair select-none ${clampedZoom > 1 ? "touch-pan-x" : "touch-none"}`}
                  >
                    {/* Lane 1: Audio waveform (viewport-virtualized canvas) */}
                    <div className="relative h-12 w-full overflow-hidden border-b border-border/60 bg-bg">
                      <canvas
                        ref={waveformCanvasRef}
                        aria-hidden="true"
                        className="pointer-events-none absolute top-0 block"
                        style={{
                          left: `${effectiveScrollLeft}px`,
                          width: `${viewportWidth}px`,
                          height: `${WAVEFORM_HEIGHT_PX}px`,
                        }}
                      />
                    </div>

                    {/* Lane 2: Inline thumbnail filmstrip (viewport-virtualized 16:9 tiles) */}
                    <div className="pointer-events-none relative h-11 w-full overflow-hidden bg-black">
                      {filmstripTiles.map((tile) => (
                        <div
                          key={tile.idx}
                          className="absolute inset-y-0 overflow-hidden border-r border-black/40 bg-black"
                          style={{ left: `${tile.leftPx}px`, width: `${tile.widthPx}px` }}
                        >
                          <div className="h-full w-full" style={tile.style} />
                        </div>
                      ))}
                    </div>

                    {/* Dimmed scrims outside selected range */}
                    <div
                      className="pointer-events-none absolute inset-y-0 left-0 bg-black/55"
                      style={{ width: `${startPct}%` }}
                    />
                    <div
                      className="pointer-events-none absolute inset-y-0 right-0 bg-black/55"
                      style={{ width: `${Math.max(0, 100 - endPct)}%` }}
                    />

                    {/* Selected range border frame spanning both lanes */}
                    <div
                      className="pointer-events-none absolute inset-y-0 border-y-2 border-indigo-400/90"
                      style={{
                        left: `${startPct}%`,
                        width: `${Math.max(0, endPct - startPct)}%`,
                      }}
                    />

                    {/* Video playhead cursor */}
                    {hlsPlaylistUrl ? (
                      <div
                        className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-sky-300 shadow-[0_0_6px_rgba(125,211,252,0.85)]"
                        style={{ left: `${playheadPct}%` }}
                      />
                    ) : null}

                    {/* Hover scrub cursor spanning both lanes */}
                    {hoverPct !== null && !activeDrag ? (
                      <div
                        className="pointer-events-none absolute inset-y-0 z-10 w-0.5 bg-white/80"
                        style={{ left: `${hoverPct}%` }}
                      />
                    ) : null}

                    {/* Start handle */}
                    <div
                      role="slider"
                      tabIndex={0}
                      data-handle="start"
                      aria-label="Clip start time"
                      aria-valuemin={minStartMs}
                      aria-valuemax={Math.max(minStartMs, effectiveEndMs - minSelectionMs)}
                      aria-valuenow={effectiveStartMs}
                      aria-valuetext={formatClockTime(effectiveStartMs, timezone, true)}
                      onKeyDown={(e) => handleHandleKeyDown("start", e)}
                      style={{ left: `${startPct}%` }}
                      className="group absolute inset-y-0 z-20 flex w-6 -translate-x-1/2 touch-none cursor-ew-resize items-center justify-center focus:outline-none"
                    >
                      <span className="flex h-full w-2.5 items-center justify-center rounded-sm border border-white/85 bg-indigo-500 shadow-md shadow-black/60 transition group-focus-visible:ring-2 group-focus-visible:ring-white">
                        <span className="h-6 w-0.5 rounded-full bg-white/85" aria-hidden="true" />
                      </span>
                    </div>

                    {/* End handle */}
                    <div
                      role="slider"
                      tabIndex={0}
                      data-handle="end"
                      aria-label="Clip end time"
                      aria-valuemin={Math.min(maxEndMs, effectiveStartMs + minSelectionMs)}
                      aria-valuemax={maxEndMs}
                      aria-valuenow={effectiveEndMs}
                      aria-valuetext={formatClockTime(effectiveEndMs, timezone, true)}
                      onKeyDown={(e) => handleHandleKeyDown("end", e)}
                      style={{ left: `${endPct}%` }}
                      className="group absolute inset-y-0 z-20 flex w-6 -translate-x-1/2 touch-none cursor-ew-resize items-center justify-center focus:outline-none"
                    >
                      <span className="flex h-full w-2.5 items-center justify-center rounded-sm border border-white/85 bg-emerald-500 shadow-md shadow-black/60 transition group-focus-visible:ring-2 group-focus-visible:ring-white">
                        <span className="h-6 w-0.5 rounded-full bg-white/85" aria-hidden="true" />
                      </span>
                    </div>
                  </div>
                </div>
              </div>
            </div>
            </div>

            {!waveformData.hasAny ? (
              <p className="text-[11px] text-subtle">
                Audio waveform appears automatically as new chunks finish recording.
              </p>
            ) : null}
          </div>

          {sessionsInTimeline.length > 0 ? (
            <details className="rounded-xl border border-border bg-bg/50">
              <summary className="flex min-h-11 cursor-pointer items-center justify-between px-3.5 text-xs font-semibold text-muted transition hover:text-ink">
                <span>
                  {sessionsOnlyMine
                    ? `Sessions in timeline (${visibleSessions.length} of ${sessionsInTimeline.length})`
                    : `Sessions in timeline (${sessionsInTimeline.length})`}
                </span>
              </summary>
              {(mySets.length > 0 || sessionsOnlyMine) && sessionsInTimeline.length > 1 ? (
                <div className="flex flex-wrap items-center gap-1.5 border-t border-border/60 bg-surface/60 p-2.5">
                  <button
                    type="button"
                    aria-pressed={sessionsOnlyMine}
                    onClick={() => setSessionsOnlyMine((prev) => !prev)}
                    className={`min-h-11 rounded-lg border px-2.5 text-xs font-medium transition sm:min-h-8 ${
                      sessionsOnlyMine
                        ? "border-sky-400/65 bg-sky-500/20 text-sky-100"
                        : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
                    }`}
                  >
                    Mine
                  </button>
                </div>
              ) : null}
              <div className="max-h-64 divide-y divide-border/60 overflow-y-auto border-t border-border/60">
                {visibleSessions.length === 0 ? (
                  <div className="flex flex-wrap items-center justify-between gap-2 px-3.5 py-3 text-xs text-muted">
                    <span>No sessions match your filter.</span>
                    <button
                      type="button"
                      onClick={() => setSessionsOnlyMine(false)}
                      className="min-h-11 rounded-lg border border-border-strong bg-elevated px-3 text-xs font-semibold text-ink transition hover:bg-border sm:min-h-8"
                    >
                      Show all
                    </button>
                  </div>
                ) : (
                  visibleSessions.map((session) => {
                    const color = getPlayerColor({
                      label: session.label,
                      mapped: session.mapped,
                      isMe: session.isMe,
                      basicMode: session.basicMode,
                    });
                    const dur = formatSpanDuration((session.endMs - session.startMs) / 1000);
                    return (
                      <button
                        key={`sess-${session.key}`}
                        type="button"
                        onClick={() => selectRange(session.startMs, session.endMs)}
                        className="flex min-h-11 w-full items-center justify-between gap-3 px-3.5 py-2 text-left text-xs transition hover:bg-elevated/80 focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent"
                      >
                        <span className="flex min-w-0 flex-1 items-center gap-2">
                          <span
                            className={`h-2 w-2 shrink-0 rounded-full ${color.dot}`}
                            aria-hidden="true"
                          />
                          <span className="shrink-0 font-mono text-[10px] font-semibold text-subtle">
                            {session.laneLabel}
                          </span>
                          <span
                            className={`truncate ${session.isMe ? "font-semibold text-sky-200" : "font-medium text-ink"}`}
                          >
                            {session.label}
                          </span>
                          {session.songCount > 0 ? (
                            <span className="shrink-0 text-[11px] text-subtle">
                              {session.songCount === 1 ? "1 song" : `${session.songCount} songs`}
                            </span>
                          ) : null}
                        </span>
                        <span className="shrink-0 font-mono text-[11px] text-subtle">
                          {formatClockTime(session.startMs, timezone, false)}–
                          {formatClockTime(session.endMs, timezone, false)}
                          {dur ? ` · ${dur}` : ""}
                        </span>
                      </button>
                    );
                  })
                )}
              </div>
            </details>
          ) : null}

          {songsInTimeline.length > 0 ? (
            <details className="rounded-xl border border-border bg-bg/50">
              <summary className="flex min-h-11 cursor-pointer items-center justify-between px-3.5 text-xs font-semibold text-muted transition hover:text-ink">
                <span>
                  {songFilterActive
                    ? `Songs in timeline (${filteredSongsInTimeline.length} of ${songsInTimeline.length})`
                    : `Songs in timeline (${songsInTimeline.length})`}
                </span>
              </summary>
              {showSongFilterHeader ? (
                <div className="space-y-2 border-t border-border/60 bg-surface/60 p-2.5">
                  <div className="relative">
                    <input
                      type="search"
                      aria-label="Filter timeline songs"
                      placeholder="Search song, chart, or player…"
                      value={songFilter.query}
                      onChange={(e) =>
                        setSongFilter((prev) => ({ ...prev, query: e.target.value }))
                      }
                      className="min-h-11 w-full rounded-lg border border-border-strong bg-bg px-3 pr-11 text-base text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30 sm:min-h-9 sm:pr-9 sm:text-sm"
                    />
                    {songFilter.query ? (
                      <button
                        type="button"
                        aria-label="Clear song search"
                        onClick={() => setSongFilter((prev) => ({ ...prev, query: "" }))}
                        className="absolute inset-y-0 right-0 inline-flex min-w-11 items-center justify-center rounded-r-lg text-sm font-semibold text-subtle transition hover:text-ink sm:min-w-9"
                      >
                        ×
                      </button>
                    ) : null}
                  </div>
                  {hasMySongs ||
                  songFilter.onlyMine ||
                  hasSDCharts ||
                  songFilter.chartMode !== "all" ||
                  hasSongOutcomes ||
                  songFilter.outcome !== "all" ||
                  songFilterActive ? (
                    <div className="flex flex-wrap items-center gap-1.5">
                      {hasMySongs || songFilter.onlyMine ? (
                        <button
                          type="button"
                          aria-pressed={songFilter.onlyMine}
                          onClick={() =>
                            setSongFilter((prev) => ({ ...prev, onlyMine: !prev.onlyMine }))
                          }
                          className={`min-h-11 rounded-lg border px-2.5 text-xs font-medium transition sm:min-h-8 ${
                            songFilter.onlyMine
                              ? "border-sky-400/65 bg-sky-500/20 text-sky-100"
                              : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
                          }`}
                        >
                          Mine
                        </button>
                      ) : null}
                      {hasSDCharts || songFilter.chartMode !== "all" ? (
                        <div
                          role="group"
                          aria-label="Filter songs by chart mode"
                          className="inline-flex items-center gap-1"
                        >
                          {(
                            [
                              ["singles", "S", "Singles"],
                              ["doubles", "D", "Doubles"],
                            ] as const
                          ).map(([mode, shortLabel, label]) => {
                            const active = songFilter.chartMode === mode;
                            return (
                              <button
                                key={mode}
                                type="button"
                                aria-pressed={active}
                                aria-label={label}
                                title={label}
                                onClick={() =>
                                  setSongFilter((prev) => ({
                                    ...prev,
                                    chartMode: prev.chartMode === mode ? "all" : mode,
                                  }))
                                }
                                className={`min-h-11 min-w-11 rounded-lg border px-2.5 text-xs font-semibold transition sm:min-h-8 sm:min-w-8 ${
                                  active
                                    ? "border-accent/65 bg-accent/20 text-ink"
                                    : "border-border bg-bg text-muted hover:border-border-strong hover:text-ink"
                                }`}
                              >
                                {shortLabel}
                              </button>
                            );
                          })}
                        </div>
                      ) : null}
                      {hasSongOutcomes || songFilter.outcome !== "all" ? (
                        <div
                          role="group"
                          aria-label="Filter songs by outcome"
                          className="inline-flex items-center gap-1"
                        >
                          {(
                            [
                              ["passed", "Passed"],
                              ["failed", "Failed"],
                            ] as const
                          ).map(([value, label]) => {
                            const active = songFilter.outcome === value;
                            return (
                              <button
                                key={value}
                                type="button"
                                aria-pressed={active}
                                onClick={() =>
                                  setSongFilter((prev) => ({
                                    ...prev,
                                    outcome: prev.outcome === value ? "all" : value,
                                  }))
                                }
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
                      {songFilterActive ? (
                        <button
                          type="button"
                          onClick={() => setSongFilter(DEFAULT_SONG_FILTER)}
                          className="ml-auto min-h-11 rounded-lg border border-border-strong bg-elevated px-2.5 text-xs font-semibold text-ink transition hover:bg-border sm:min-h-8"
                        >
                          Clear
                        </button>
                      ) : null}
                    </div>
                  ) : null}
                </div>
              ) : null}
              <div className="max-h-64 divide-y divide-border/60 overflow-y-auto border-t border-border/60">
                {filteredSongsInTimeline.length === 0 ? (
                  <div className="flex flex-wrap items-center justify-between gap-2 px-3.5 py-3 text-xs text-muted">
                    <span>No songs match your filters.</span>
                    <button
                      type="button"
                      onClick={() => setSongFilter(DEFAULT_SONG_FILTER)}
                      className="min-h-11 rounded-lg border border-border-strong bg-elevated px-3 text-xs font-semibold text-ink transition hover:bg-border sm:min-h-8"
                    >
                      Clear filters
                    </button>
                  </div>
                ) : (
                  filteredSongsInTimeline.map(({ laneLabel, song }) => (
                    <button
                      key={`list-${song.key}`}
                      type="button"
                      onClick={() => selectSong(song)}
                      className="flex min-h-11 w-full items-center justify-between gap-3 px-3.5 py-2 text-left text-xs transition hover:bg-elevated/80 focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent"
                    >
                      <span className="min-w-0 flex-1">
                        <span className="mr-1.5 font-mono text-[10px] font-semibold text-subtle">
                          {laneLabel}
                        </span>
                        <span className={song.isMe ? "font-semibold text-sky-200" : "font-medium text-ink"}>
                          {song.pillLabel}
                        </span>
                      </span>
                      <span className="shrink-0 font-mono text-[11px] text-subtle">
                        {formatClockTime(song.startMs, timezone, false)}
                      </span>
                    </button>
                  ))
                )}
              </div>
            </details>
          ) : null}

          {/* Fine -5s / +5s nudge controls & selected duration badge */}
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-bg/60 p-3">
            <div className="flex items-center gap-1.5">
              <span className="mr-1 text-[11px] font-semibold uppercase tracking-wide text-indigo-300">
                Start
              </span>
              <button
                type="button"
                disabled={effectiveStartMs <= minStartMs}
                onClick={() => applyStart(effectiveStartMs - NUDGE_MS, true)}
                className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                -5s
              </button>
              <button
                type="button"
                disabled={effectiveStartMs >= effectiveEndMs - minSelectionMs}
                onClick={() => applyStart(effectiveStartMs + NUDGE_MS, true)}
                className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                +5s
              </button>
            </div>

            <span className="rounded-full border border-indigo-400/35 bg-indigo-500/15 px-3 py-1 font-mono text-xs font-semibold text-indigo-100">
              Selected: {formatDuration(selectedSec) || "0:00"}
            </span>

            <div className="flex items-center gap-1.5">
              <span className="mr-1 text-[11px] font-semibold uppercase tracking-wide text-emerald-300">
                End
              </span>
              <button
                type="button"
                disabled={effectiveEndMs <= effectiveStartMs + minSelectionMs}
                onClick={() => applyEnd(effectiveEndMs - NUDGE_MS, true)}
                className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                -5s
              </button>
              <button
                type="button"
                disabled={effectiveEndMs >= maxEndMs}
                onClick={() => applyEnd(effectiveEndMs + NUDGE_MS, true)}
                className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-border-strong bg-elevated px-2.5 py-1 font-mono text-xs font-medium text-ink transition hover:bg-border disabled:cursor-not-allowed disabled:opacity-40"
              >
                +5s
              </button>
            </div>
          </div>

          {/* Quick presets */}
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-[11px] font-medium uppercase tracking-wide text-subtle">
              Quick select
            </span>
            {PRESETS.map((preset) => (
              <button
                key={preset.label}
                type="button"
                onClick={() => applyPreset(preset.ms)}
                className="min-h-6 pointer-coarse:min-h-11 rounded-lg border border-border bg-elevated px-2.5 py-1 text-xs font-medium text-muted transition hover:border-border-strong hover:text-ink"
              >
                {preset.label}
              </button>
            ))}
          </div>

          {/* Amber warning over 14:55 */}
          {exceedsUnverifiedLimit ? (
            <div
              role="status"
              className="rounded-xl border border-warn/40 bg-warn/12 px-3.5 py-2.5 text-xs leading-relaxed text-amber-200"
            >
              Clips over 15:00 require a verified YouTube account to upload to YouTube (preview
              &amp; MP4 download have no length limit).
            </div>
          ) : null}

          {validationError ? (
            <div
              role="alert"
              className="rounded-xl border border-danger/35 bg-danger/10 px-3.5 py-2 text-xs text-red-200"
            >
              {validationError}
            </div>
          ) : null}

          {/* Optional title + Extract Clip CTA */}
          <div className="flex flex-col gap-2.5 sm:flex-row sm:items-center">
            <input
              type="text"
              maxLength={100}
              value={customTitle}
              onChange={(e) => {
                setCustomTitle(e.target.value);
                if (validationError) setValidationError("");
              }}
              placeholder="Optional clip title (e.g. Tournament Finals Set)"
              aria-label="Clip title"
              className="min-w-0 flex-1 rounded-xl border border-border-strong bg-bg px-3.5 py-2.5 text-sm text-ink placeholder:text-subtle focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/30"
            />
            <button
              type="button"
              disabled={extracting || selectedSec <= 0}
              onClick={() => void handleSubmitExtract()}
              className="inline-flex pointer-coarse:min-h-11 shrink-0 items-center justify-center rounded-xl bg-accent px-5 py-2.5 text-sm font-semibold text-white shadow-sm shadow-accent/25 transition hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-55"
            >
              {extracting ? "Queueing Extract…" : "Extract Clip"}
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
