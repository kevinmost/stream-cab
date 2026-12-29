package media

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func requireFFmpeg(t *testing.T) (ffmpegBin, ffprobeBin string) {
	t.Helper()
	ff, ffErr := exec.LookPath("ffmpeg")
	fp, fpErr := exec.LookPath("ffprobe")
	if ffErr != nil || fpErr != nil {
		msg := fmt.Sprintf("ffmpeg/ffprobe required for media extraction test (ffmpeg=%v, ffprobe=%v)", ffErr, fpErr)
		if os.Getenv("STREAM_CAB_REQUIRE_FFMPEG") == "1" {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}
	return ff, fp
}

func runTool(t *testing.T, bin string, args ...string) string {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", bin, args, err, string(out))
	}
	return string(out)
}

type packetInfo struct {
	pts  float64
	hash string
}

func probePackets(t *testing.T, ffprobeBin, filePath, streamSel string) []packetInfo {
	t.Helper()
	out := runTool(t, ffprobeBin,
		"-v", "error",
		"-select_streams", streamSel,
		"-show_entries", "packet=pts_time,data_hash",
		"-show_data_hash", "md5",
		"-of", "csv=p=0",
		filePath,
	)
	var pkts []packetInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.Split(strings.Trim(strings.TrimSpace(line), ","), ",")
		if len(parts) < 2 {
			continue
		}
		pts, err := strconv.ParseFloat(parts[0], 64)
		if err != nil {
			continue
		}
		pkts = append(pkts, packetInfo{pts: pts, hash: parts[1]})
	}
	return pkts
}

func buildTestSourceMKV(t *testing.T, ffmpegBin, ffprobeBin string, durationSec int) (srcPath string, hashToPTS map[string]float64) {
	t.Helper()
	srcPath = filepath.Join(t.TempDir(), "full.mkv")
	runTool(t, ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=160x90:rate=10:duration=%d", durationSec),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=44100:duration=%d", durationSec),
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-bf", "0", "-g", "10", "-keyint_min", "10", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "64k",
		srcPath,
	)
	counts := make(map[string]int)
	firstPTS := make(map[string]float64)
	for _, p := range probePackets(t, ffprobeBin, srcPath, "v:0") {
		counts[p.hash]++
		if counts[p.hash] == 1 {
			firstPTS[p.hash] = p.pts
		}
	}
	hashToPTS = make(map[string]float64, len(firstPTS))
	for h, n := range counts {
		if n == 1 {
			hashToPTS[h] = firstPTS[h]
		}
	}
	return srcPath, hashToPTS
}

func cutCopyMKV(t *testing.T, ffmpegBin, srcPath, dstPath string, startSec, durSec int) {
	t.Helper()
	runTool(t, ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-ss", strconv.Itoa(startSec),
		"-i", srcPath,
		"-t", strconv.Itoa(durSec),
		"-c", "copy",
		dstPath,
	)
}

func assertClipContent(t *testing.T, ffprobeBin, clipPath string, srcMap map[string]float64, wantStart, wantEnd, startEndTol float64) {
	t.Helper()
	vPkts := probePackets(t, ffprobeBin, clipPath, "v:0")
	if len(vPkts) == 0 {
		t.Fatalf("%s: no video packets", clipPath)
	}
	aPkts := probePackets(t, ffprobeBin, clipPath, "a:0")
	if len(aPkts) == 0 {
		t.Fatalf("%s: no audio packets", clipPath)
	}
	if vPkts[0].pts > 0.5 {
		t.Fatalf("%s: first video pts = %.3fs, want <= 0.5s", clipPath, vPkts[0].pts)
	}
	if aPkts[0].pts > 0.5 {
		t.Fatalf("%s: first audio pts = %.3fs, want <= 0.5s", clipPath, aPkts[0].pts)
	}

	var matched []float64
	for _, p := range vPkts {
		if srcPTS, ok := srcMap[p.hash]; ok {
			matched = append(matched, srcPTS)
		}
	}
	if len(matched) < 5 {
		t.Fatalf("%s: only %d video packets matched source map", clipPath, len(matched))
	}
	gotStart := matched[0]
	gotEnd := matched[len(matched)-1]
	if math.Abs(gotStart-wantStart) > startEndTol {
		t.Fatalf("%s: content start = %.2fs, want %.2fs (±%.2fs)", clipPath, gotStart, wantStart, startEndTol)
	}
	if math.Abs(gotEnd-wantEnd) > startEndTol {
		t.Fatalf("%s: content end = %.2fs, want %.2fs (±%.2fs)", clipPath, gotEnd, wantEnd, startEndTol)
	}
	for i := 1; i < len(matched); i++ {
		delta := matched[i] - matched[i-1]
		if delta < 0 {
			t.Fatalf("%s: content jumped backward from %.2fs to %.2fs at matched[%d]", clipPath, matched[i-1], matched[i], i)
		}
		// Allow up to ~1.5s forward step across GOP boundary / keyframe SPS rewrite.
		if delta > 1.5 {
			t.Fatalf("%s: content jumped forward by %.2fs (%.2fs -> %.2fs) at matched[%d]", clipPath, delta, matched[i-1], matched[i], i)
		}
	}
}

func TestExtractRangeIncidentWithReplaysAndOverlaps(t *testing.T) {
	ffmpegBin, ffprobeBin := requireFFmpeg(t)
	srcPath, srcMap := buildTestSourceMKV(t, ffmpegBin, ffprobeBin, 80)

	t0 := time.Now().Add(-120 * time.Second).UTC().Truncate(time.Second)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

	for _, mode := range []struct {
		name      string
		dedicated bool
	}{
		{name: "auto_detected_filters_replay", dedicated: false},
		{name: "dedicated_handles_overlapping_chunk", dedicated: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, replayDur := range []int{20, 32, 40, 50} {
				t.Run(fmt.Sprintf("replay_%ds", replayDur), func(t *testing.T) {
					dvrDir := t.TempDir()
					dataDir := t.TempDir()
					put := func(name string, srcStart, dur int, endSec float64) string {
						p := filepath.Join(dvrDir, name)
						cutCopyMKV(t, ffmpegBin, srcPath, p, srcStart, dur)
						if err := os.Chtimes(p, at(endSec), at(endSec)); err != nil {
							t.Fatal(err)
						}
						return p
					}
					put("2026-12-29_16-21-25.mkv", 0, 20, 20)
					put("2026-12-29_16-26-25.mkv", 20, 20, 40)
					active := put("2026-12-29_16-31-25.mkv", 40, 20, 50)
					replayStart := max(0, 50-replayDur)
					replayName := "Replay 2026-12-29 16-33-20.mkv"
					if mode.dedicated {
						replayName = "2026-12-29_16-25-00.mkv"
					}
					put(replayName, replayStart, 50-replayStart, 50)

					cfgDir := ""
					if mode.dedicated {
						cfgDir = dvrDir
					}
					mgr := NewDVRManager(cfgDir, 6*time.Hour, filepath.Join(dataDir, "clips"), filepath.Join(dataDir, "sprites"), filepath.Join(dataDir, "tmp"), "", ffmpegBin, ffprobeBin, nil)
					if !mode.dedicated {
						mgr.SetDetectedDir(dvrDir)
					}

					// Incident 7c2a shape: overlaps c2 and replay while c3 is active.
					r1, err := mgr.ExtractRange(context.Background(), active, at(32), at(46), "inc-7c2a")
					if !mode.dedicated {
						// Replay is filtered out in auto-detected mode, so finalized chunks only reach 40s.
						if err == nil {
							t.Fatalf("7c2a expected error while c3 is active and replay is filtered out, got %+v", r1)
						}
					} else {
						if err != nil {
							t.Fatalf("7c2a ExtractRange: %v", err)
						}
						assertClipContent(t, ffprobeBin, r1.Path, srcMap, 32, 46, 1.5)
					}

					// Roll over c3 and test both 7c2a (crossing c2->c3) and 3415 (starting in replay tail, ending in c3).
					if err := os.Chtimes(active, at(60), at(60)); err != nil {
						t.Fatal(err)
					}
					if !mode.dedicated {
						r1b, err := mgr.ExtractRange(context.Background(), "", at(32), at(46), "inc-7c2a-post")
						if err != nil {
							t.Fatalf("7c2a post-rollover ExtractRange: %v", err)
						}
						assertClipContent(t, ffprobeBin, r1b.Path, srcMap, 32, 46, 1.5)
					}
					r2, err := mgr.ExtractRange(context.Background(), "", at(47), at(58), "inc-3415")
					if err != nil {
						t.Fatalf("3415 ExtractRange: %v", err)
					}
					assertClipContent(t, ffprobeBin, r2.Path, srcMap, 47, 58, 1.5)
				})
			}
		})
	}
}

func TestExtractRangeContiguousGapsAndClockStep(t *testing.T) {
	ffmpegBin, ffprobeBin := requireFFmpeg(t)
	srcPath, srcMap := buildTestSourceMKV(t, ffmpegBin, ffprobeBin, 60)

	t0 := time.Now().Add(-180 * time.Second).UTC().Truncate(time.Second)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

	t.Run("one_two_three_chunks", func(t *testing.T) {
		dvrDir := t.TempDir()
		dataDir := t.TempDir()
		for i, name := range []string{"2026-12-29_16-00-00.mkv", "2026-12-29_16-00-20.mkv", "2026-12-29_16-00-40.mkv"} {
			p := filepath.Join(dvrDir, name)
			cutCopyMKV(t, ffmpegBin, srcPath, p, i*20, 20)
			if err := os.Chtimes(p, at(float64((i+1)*20)), at(float64((i+1)*20))); err != nil {
				t.Fatal(err)
			}
		}
		mgr := NewDVRManager(dvrDir, 6*time.Hour, filepath.Join(dataDir, "clips"), filepath.Join(dataDir, "sprites"), filepath.Join(dataDir, "tmp"), "", ffmpegBin, ffprobeBin, nil)
		for _, tc := range []struct {
			id         string
			start, end float64
			wantChunks int
		}{
			{"one", 5, 15, 1},
			{"two", 15, 25, 2},
			{"three", 15, 45, 3},
		} {
			res, err := mgr.ExtractRange(context.Background(), "", at(tc.start), at(tc.end), tc.id)
			if err != nil {
				t.Fatalf("%s: ExtractRange: %v", tc.id, err)
			}
			if res.ChunkCount != tc.wantChunks {
				t.Fatalf("%s: chunks=%d, want %d", tc.id, res.ChunkCount, tc.wantChunks)
			}
			assertClipContent(t, ffprobeBin, res.Path, srcMap, tc.start, tc.end, 1.5)
		}
	})

	t.Run("hole_returns_error", func(t *testing.T) {
		dvrDir := t.TempDir()
		dataDir := t.TempDir()
		p1 := filepath.Join(dvrDir, "2026-12-29_16-00-00.mkv")
		p2 := filepath.Join(dvrDir, "2026-12-29_16-00-30.mkv")
		cutCopyMKV(t, ffmpegBin, srcPath, p1, 0, 20)
		cutCopyMKV(t, ffmpegBin, srcPath, p2, 30, 20)
		_ = os.Chtimes(p1, at(20), at(20))
		_ = os.Chtimes(p2, at(50), at(50))

		mgr := NewDVRManager(dvrDir, 6*time.Hour, filepath.Join(dataDir, "clips"), filepath.Join(dataDir, "sprites"), filepath.Join(dataDir, "tmp"), "", ffmpegBin, ffprobeBin, nil)
		if _, err := mgr.ExtractRange(context.Background(), "", at(10), at(40), "hole"); err == nil {
			t.Fatal("expected error for 10s hole in DVR chunks")
		}
	})

	t.Run("clock_step_overlap_continuous_and_gap_errors", func(t *testing.T) {
		// +43s backward clock step causes overlapping wall times; same source content stays continuous.
		dvrDir := t.TempDir()
		dataDir := t.TempDir()
		p1 := filepath.Join(dvrDir, "2026-12-29_16-00-00.mkv")
		p2 := filepath.Join(dvrDir, "2026-12-29_16-00-20.mkv")
		cutCopyMKV(t, ffmpegBin, srcPath, p1, 0, 30)
		cutCopyMKV(t, ffmpegBin, srcPath, p2, 20, 30)
		_ = os.Chtimes(p1, at(30), at(30))
		_ = os.Chtimes(p2, at(50), at(50))
		mgr := NewDVRManager(dvrDir, 6*time.Hour, filepath.Join(dataDir, "clips"), filepath.Join(dataDir, "sprites"), filepath.Join(dataDir, "tmp"), "", ffmpegBin, ffprobeBin, nil)
		res, err := mgr.ExtractRange(context.Background(), "", at(10), at(40), "overlap-step")
		if err != nil {
			t.Fatalf("overlap clock step ExtractRange: %v", err)
		}
		assertClipContent(t, ffprobeBin, res.Path, srcMap, 10, 40, 1.5)

		// -43s forward clock step creates a 43s gap -> must error.
		gapDir := t.TempDir()
		g1 := filepath.Join(gapDir, "2026-12-29_16-00-00.mkv")
		g2 := filepath.Join(gapDir, "2026-12-29_16-01-03.mkv")
		cutCopyMKV(t, ffmpegBin, srcPath, g1, 0, 20)
		cutCopyMKV(t, ffmpegBin, srcPath, g2, 20, 20)
		_ = os.Chtimes(g1, at(20), at(20))
		_ = os.Chtimes(g2, at(83), at(83))
		gapMgr := NewDVRManager(gapDir, 6*time.Hour, filepath.Join(dataDir, "clips"), filepath.Join(dataDir, "sprites"), filepath.Join(dataDir, "tmp"), "", ffmpegBin, ffprobeBin, nil)
		if _, err := gapMgr.ExtractRange(context.Background(), "", at(10), at(70), "gap-step"); err == nil {
			t.Fatal("expected error for 43s forward clock-step gap")
		}
	})
}

func TestExtractFromHLSMultiGenerationAndDedup(t *testing.T) {
	ffmpegBin, ffprobeBin := requireFFmpeg(t)
	srcPath, srcMap := buildTestSourceMKV(t, ffmpegBin, ffprobeBin, 48)

	dataDir := t.TempDir()
	hlsDir := filepath.Join(dataDir, "hls")
	if err := os.MkdirAll(hlsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-120 * time.Second).UTC().Truncate(time.Second)

	segPattern := filepath.Join(dataDir, "part-%d.mkv")
	runTool(t, ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-i", srcPath, "-c", "copy", "-map", "0",
		"-f", "segment", "-segment_time", "16", "-reset_timestamps", "1",
		segPattern,
	)

	makeGen := func(gen, mkvPath string, startSec int) []HLSSegment {
		initFile := fmt.Sprintf("init-%s.mp4", gen)
		segPattern := fmt.Sprintf("seg-%s-%%06d.m4s", gen)
		m3u8Name := fmt.Sprintf("gen-%s.m3u8", gen)
		args := buildHLSFFmpegArgs(mkvPath, false, false, "h264", "aac", initFile, segPattern, m3u8Name)
		cmd := exec.Command(ffmpegBin, args...)
		cmd.Dir = hlsDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg HLS gen %s: %v\n%s", gen, err, string(out))
		}
		entries, err := ParseHLSPlaylist(filepath.Join(hlsDir, m3u8Name))
		if err != nil {
			t.Fatalf("ParseHLSPlaylist %s: %v", gen, err)
		}
		return entriesToSegments(gen, initFile, base.Add(time.Duration(startSec)*time.Second), entries)
	}

	g1 := makeGen("g1", filepath.Join(dataDir, "part-0.mkv"), 0)
	g2 := makeGen("g2", filepath.Join(dataDir, "part-1.mkv"), 16)
	g3 := makeGen("g3", filepath.Join(dataDir, "part-2.mkv"), 32)
	g2dup := makeGen("g2dup", filepath.Join(dataDir, "part-1.mkv"), 16)
	all := append(append(append([]HLSSegment(nil), g1...), g2...), g3...)

	mgr := NewDVRManager("", 6*time.Hour, filepath.Join(dataDir, "clips"), filepath.Join(dataDir, "sprites"), filepath.Join(dataDir, "tmp"), "", ffmpegBin, ffprobeBin, nil)
	mgr.SetHLSDir(hlsDir)

	for _, tc := range []struct {
		name       string
		segs       []HLSSegment
		start, end float64
	}{
		{"one_gen", all, 4, 12},
		{"two_gen", all, 10, 26},
		{"three_gen", all, 10, 42},
		{"three_gen_with_duplicate_overlap", append(append([]HLSSegment(nil), all...), g2dup...), 10, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := mgr.ExtractFromHLS(context.Background(), tc.segs, base.Add(time.Duration(tc.start)*time.Second), base.Add(time.Duration(tc.end)*time.Second), tc.name)
			if err != nil {
				t.Fatalf("ExtractFromHLS: %v", err)
			}
			assertClipContent(t, ffprobeBin, res.Path, srcMap, tc.start, tc.end, 1.5)
			wantDur := tc.end - tc.start
			if math.Abs(res.DurationSec-wantDur) > 2.0 {
				t.Fatalf("DurationSec = %.2f, want ~%.2f", res.DurationSec, wantDur)
			}
			probed, err := probeDuration(context.Background(), ffprobeBin, res.Path)
			if err != nil {
				t.Fatalf("probeDuration: %v", err)
			}
			if math.Abs(res.DurationSec-probed) > 0.05 {
				t.Fatalf("reported DurationSec=%.3f != probed=%.3f", res.DurationSec, probed)
			}
		})
	}

	t.Run("missing_segment_file_errors", func(t *testing.T) {
		victim := filepath.Join(hlsDir, g2[0].MediaFile)
		if err := os.Remove(victim); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.ExtractFromHLS(context.Background(), all, base.Add(10*time.Second), base.Add(26*time.Second), "missing-seg"); err == nil {
			t.Fatal("expected error when an HLS .m4s file is missing")
		}
	})
}
