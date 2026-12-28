// Command demo-bundle turns one cab recording into the files that the public demo serves. It runs
// the cab daemon's own code for segments, filmstrips, waveforms and clips, so that the demo looks
// like a real cab. See docs/demo.md.
package main

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/demo"
	"github.com/kevinmost/stream-cab/internal/media"
)

const (
	placeholderViewer = "PLAYER#0001"
	minChunkSec       = 20
)

type options struct {
	input, songs, timeline, start, viewerTag, gameType, detection, out string
	chunk, placeholder                                                 time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.input, "input", "", "cab recording (.mkv)")
	flag.StringVar(&o.songs, "songs", "", "JSON file that lists the songs, with times from the start of the recording")
	flag.StringVar(&o.timeline, "timeline", "", "saved reply of the cab's dvr/timeline API call, instead of -songs")
	flag.StringVar(&o.start, "recording-start", "", "when the recording started, for -timeline (RFC 3339; default: from an OBS file name)")
	flag.StringVar(&o.viewerTag, "viewer-tag", "", "game tag of the player that demo visitors play as")
	flag.StringVar(&o.gameType, "game-type", "piu_phoenix_2", "game detection profile")
	flag.StringVar(&o.detection, "detection", "", "saved result_json of a Test Detection run (optional)")
	flag.StringVar(&o.out, "out", "demo-assets.zip", "file to write")
	flag.DurationVar(&o.chunk, "chunk", 5*time.Minute, "length of a recording chunk")
	flag.DurationVar(&o.placeholder, "placeholder", 0, "make a test pattern of this length instead of using -input")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, o); err != nil {
		fmt.Fprintln(os.Stderr, "demo-bundle:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) error {
	if (o.input == "") == (o.placeholder == 0) {
		return errors.New("give either -input or -placeholder")
	}
	if o.placeholder == 0 {
		if (o.songs == "") == (o.timeline == "") {
			return errors.New("give either -songs or -timeline")
		}
		if o.viewerTag == "" {
			return errors.New("-viewer-tag is required")
		}
	}
	if o.chunk < minChunkSec*time.Second || o.chunk%(4*time.Second) != 0 {
		return errors.New("-chunk must be a multiple of 4s and at least 20s")
	}
	work, err := os.MkdirTemp("", "demo-bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	fmt.Println("Encoding the recording…")
	recordings := filepath.Join(work, "recordings")
	if err := os.Mkdir(recordings, 0o755); err != nil {
		return err
	}
	if err := encode(ctx, o, recordings); err != nil {
		return err
	}

	m := demo.Manifest{Version: demo.ManifestVersion, ViewerTag: o.viewerTag, GameType: o.gameType}
	bundle := filepath.Join(work, "bundle")
	if err := os.Mkdir(bundle, 0o755); err != nil {
		return err
	}
	fmt.Println("Making segments, filmstrips and waveforms…")
	dvr := media.NewDVRManager(recordings, 6*time.Hour, filepath.Join(work, "clips"), filepath.Join(work, "sprites"),
		filepath.Join(work, "tmp"), "", "ffmpeg", "ffprobe", slog.Default())
	chunks, err := addChunks(ctx, dvr, bundle, &m)
	if err != nil {
		return err
	}
	loopMs := int64(0)
	for _, ch := range m.Chunks {
		for _, ms := range ch.SegmentsMs {
			loopMs += int64(ms)
		}
	}

	switch {
	case o.placeholder > 0:
		addPlaceholderSongs(&m, loopMs)
	case o.songs != "":
		err = addSongsFile(&m, o.songs)
	default:
		err = addTimelineFile(&m, o)
	}
	if err != nil {
		return err
	}
	trimToLoop(&m, loopMs)
	if len(m.Songs) == 0 {
		return errors.New("no songs are inside the recording; check the times")
	}

	fmt.Println("Cutting song clips…")
	if err := addClips(ctx, dvr, chunks, bundle, &m); err != nil {
		return err
	}
	if o.detection != "" {
		if err := addDetection(o.detection, bundle, &m); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bundle, demo.ManifestName), raw, 0o644); err != nil {
		return err
	}
	if _, err := demo.Load(bundle, "check"); err != nil {
		return err
	}
	sum, size, err := writeZip(bundle, o.out)
	if err != nil {
		return err
	}
	report(m, loopMs, o.out, sum, size)
	return nil
}

func ffmpeg(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{"-y", "-hide_banner", "-loglevel", "error"}, args...)...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	return nil
}

// encode writes the recording as 720p chunks with a key frame every 2 seconds and no metadata.
func encode(ctx context.Context, o options, dir string) error {
	var args []string
	if o.placeholder > 0 {
		sec := strconv.FormatFloat(o.placeholder.Seconds(), 'f', 0, 64)
		args = []string{
			"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30:duration=" + sec,
			"-f", "lavfi", "-i", "sine=frequency=330:beep_factor=4:sample_rate=48000:duration=" + sec,
			"-map", "0:v:0", "-map", "1:a:0", "-af", "volume=0.2",
		}
	} else {
		args = []string{"-i", o.input, "-map", "0:v:0", "-map", "0:a:0?"}
	}
	args = append(args,
		"-map_metadata", "-1", "-map_chapters", "-1",
		"-vf", "scale=-2:min(720\\,ih),format=yuv420p", "-r", "30",
		"-c:v", "libx264", "-preset", "medium", "-profile:v", "high",
		"-b:v", "2000k", "-maxrate", "2400k", "-bufsize", "4000k",
		"-g", "60", "-keyint_min", "60", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2", "-ar", "48000",
		"-f", "segment", "-segment_time", strconv.FormatFloat(o.chunk.Seconds(), 'f', 0, 64),
		"-reset_timestamps", "1", filepath.Join(dir, "recording-%02d.mkv"),
	)
	return ffmpeg(ctx, args...)
}

func addChunks(ctx context.Context, dvr *media.DVRManager, bundle string, m *demo.Manifest) ([]media.DVRChunk, error) {
	paths, err := filepath.Glob(filepath.Join(dvr.Dir(), "*.mkv"))
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	// The daemon takes a file's modification time as the moment its recording ended.
	at := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	for i, path := range paths {
		out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
		if err != nil {
			return nil, fmt.Errorf("ffprobe %s: %w", filepath.Base(path), err)
		}
		sec, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
		if err != nil {
			return nil, err
		}
		if i > 0 && sec < minChunkSec {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		}
		at = at.Add(time.Duration(sec * float64(time.Second)))
		if err := os.Chtimes(path, at, at); err != nil {
			return nil, err
		}
		at = at.Add(time.Second)
	}
	chunks, err := dvr.ListChunks(ctx, "")
	if err != nil {
		return nil, err
	}
	hls := media.NewHLSManager(dvr)
	if added, _ := hls.BackfillChunks(ctx, chunks, false, 0); added != len(chunks) || added == 0 {
		return nil, fmt.Errorf("made segments for %d of %d chunks", added, len(chunks))
	}
	segments := hls.Segments()
	for i, ch := range chunks {
		end := ch.EndTime
		out := demo.Chunk{ID: fmt.Sprintf("demo-%02d", i+1), Filename: ch.Filename, SizeBytes: ch.SizeBytes}
		for _, seg := range segments {
			if seg.StartTime.Before(ch.StartTime.Add(-time.Millisecond)) || !seg.StartTime.Before(end) {
				continue
			}
			if out.Generation == "" {
				out.Generation = seg.Generation
				if err := copyFile(filepath.Join(dvr.HLSDir(), seg.InitFile), filepath.Join(bundle, demo.InitFile(seg.Generation))); err != nil {
					return nil, err
				}
			}
			name := demo.SegmentFile(seg.Generation, len(out.SegmentsMs))
			if seg.Generation != out.Generation || seg.MediaFile != name {
				return nil, fmt.Errorf("unexpected segment %s", seg.MediaFile)
			}
			if err := copyFile(filepath.Join(dvr.HLSDir(), seg.MediaFile), filepath.Join(bundle, name)); err != nil {
				return nil, err
			}
			out.SegmentsMs = append(out.SegmentsMs, int(seg.DurationSec*1000+0.5))
		}
		sprite, err := dvr.EnsureStoryboard(ctx, ch)
		if err != nil {
			return nil, err
		}
		out.SpriteFile = fmt.Sprintf("filmstrip-%02d.jpg", i+1)
		if err := copyFile(sprite.Path, filepath.Join(bundle, out.SpriteFile)); err != nil {
			return nil, err
		}
		out.SpriteCols, out.SpriteRows, out.SpriteTileW, out.SpriteTileH = sprite.Cols, sprite.Rows, sprite.TileW, sprite.TileH
		out.SpriteIntervalSec, out.SpriteFrames = sprite.IntervalSec, sprite.Frames
		wave, err := dvr.EnsureWaveform(ctx, ch)
		if err != nil {
			return nil, err
		}
		out.WaveformIntervalMs = wave.IntervalMs
		if out.WaveformPeaks, err = base64.StdEncoding.DecodeString(wave.PeaksBase64); err != nil {
			return nil, err
		}
		m.Chunks = append(m.Chunks, out)
	}
	return chunks, nil
}

func addPlaceholderSongs(m *demo.Manifest, loopMs int64) {
	m.ViewerTag = placeholderViewer
	titles := []string{"Placeholder Song", "Another Placeholder", "Third Placeholder"}
	slot := loopMs / int64(len(titles))
	for i, title := range titles {
		start := slot*int64(i) + slot/10
		end := start + slot*7/10
		players := []cloudstore.DVRSongPlayer{
			{RawTag: placeholderViewer, Side: 1, Chart: fmt.Sprintf("S%d", 17+i), Score: 946_000 + 21_000*i, Result: "passed", Plate: "ROUGH"},
			{RawTag: "RIVAL#0002", Side: 2, Chart: "S15", Score: 812_345, Result: "passed", Plate: "FAIR"},
		}
		m.Songs = append(m.Songs, demo.Song{StartMs: start, EndMs: end, Title: title, Players: players})
		m.Annotations = append(m.Annotations,
			demo.Annotation{StartMs: start - slot/20, EndMs: end, Side: 1, RawTags: []string{placeholderViewer}},
			demo.Annotation{StartMs: start - slot/20, EndMs: end, Side: 2, RawTags: []string{"RIVAL#0002"}},
		)
	}
}

// clock is a time from the start of the recording: seconds, or text such as "3:25" or "3:25.5".
type clock int64

func (c *clock) UnmarshalJSON(raw []byte) error {
	var sec float64
	for part := range strings.SplitSeq(strings.Trim(string(raw), `"`), ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil || v < 0 {
			return fmt.Errorf("bad time %s", raw)
		}
		sec = sec*60 + v
	}
	*c = clock(sec*1000 + 0.5)
	return nil
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func addSongsFile(m *demo.Manifest, path string) error {
	var songs []struct {
		Title   string                     `json:"title"`
		Start   clock                      `json:"start"`
		End     clock                      `json:"end"`
		Outcome string                     `json:"outcome"`
		Players []cloudstore.DVRSongPlayer `json:"players"`
	}
	if err := readJSON(path, &songs); err != nil {
		return err
	}
	for _, s := range songs {
		m.Songs = append(m.Songs, demo.Song{StartMs: int64(s.Start), EndMs: int64(s.End), Outcome: s.Outcome, Title: s.Title, Players: s.Players})
		for _, p := range s.Players {
			if p.RawTag != "" {
				m.Annotations = append(m.Annotations, demo.Annotation{StartMs: int64(s.Start), EndMs: int64(s.End), Side: p.Side, RawTags: []string{p.RawTag}})
			}
		}
	}
	return nil
}

var obsNameRe = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})[ _](\d{2}-\d{2}-\d{2})`)

func recordingStart(o options) (time.Time, error) {
	if o.start != "" {
		return time.Parse(time.RFC3339, o.start)
	}
	match := obsNameRe.FindStringSubmatch(filepath.Base(o.input))
	if match == nil {
		return time.Time{}, errors.New("-recording-start is required, because the file name has no date and time")
	}
	return time.ParseInLocation("2006-01-02 15-04-05", match[1]+" "+match[2], time.Local)
}

func addTimelineFile(m *demo.Manifest, o options) error {
	start, err := recordingStart(o)
	if err != nil {
		return err
	}
	// Only the tags seen on screen are kept: names and account IDs stay out of the bundle.
	var tl struct {
		Songs []struct {
			cloudstore.DVRSongAnnotation
		} `json:"songs"`
		Annotations []struct {
			StartTime time.Time `json:"start_time"`
			EndTime   time.Time `json:"end_time"`
			Side      int       `json:"side"`
			Players   []struct {
				RawTag string `json:"raw_tag"`
			} `json:"players"`
		} `json:"annotations"`
	}
	if err := readJSON(o.timeline, &tl); err != nil {
		return err
	}
	since := func(t time.Time) int64 { return t.Sub(start).Milliseconds() }
	for _, s := range tl.Songs {
		m.Songs = append(m.Songs, demo.Song{StartMs: since(s.StartTime), EndMs: since(s.EndTime), TailSec: s.TailSec, Outcome: s.Outcome, Title: s.Title, Players: s.Players})
	}
	for _, a := range tl.Annotations {
		ann := demo.Annotation{StartMs: since(a.StartTime), EndMs: since(a.EndTime), Side: a.Side}
		for _, p := range a.Players {
			ann.RawTags = append(ann.RawTags, p.RawTag)
		}
		m.Annotations = append(m.Annotations, ann)
	}
	return nil
}

// trimToLoop drops songs that the recording does not fully show and shortens tag spans to fit.
func trimToLoop(m *demo.Manifest, loopMs int64) {
	for i := range m.Songs {
		// The padding after a song's final screen may run past the end of the recording.
		song := &m.Songs[i]
		if over := song.EndMs - loopMs; over > 0 && over <= int64(song.TailSec*1000) {
			song.EndMs = loopMs
			song.TailSec -= float64(over) / 1000
		}
	}
	m.Songs = slices.DeleteFunc(m.Songs, func(s demo.Song) bool {
		outside := s.StartMs < 0 || s.EndMs > loopMs || s.EndMs-s.StartMs < 1000
		if outside {
			fmt.Printf("Skipping %q: it is not fully inside the recording.\n", s.Title)
		}
		return outside
	})
	slices.SortFunc(m.Songs, func(a, b demo.Song) int { return int(a.StartMs - b.StartMs) })
	for i := range m.Annotations {
		m.Annotations[i].StartMs = max(0, m.Annotations[i].StartMs)
		m.Annotations[i].EndMs = min(loopMs, m.Annotations[i].EndMs)
	}
	m.Annotations = slices.DeleteFunc(m.Annotations, func(a demo.Annotation) bool {
		return a.EndMs <= a.StartMs || len(a.RawTags) == 0
	})
}

func addClips(ctx context.Context, dvr *media.DVRManager, chunks []media.DVRChunk, bundle string, m *demo.Manifest) error {
	// The chunks lie a second apart on disk, but directly follow each other in the loop.
	wall := func(ms int64, isEnd bool) time.Time {
		for i, ch := range m.Chunks {
			length := int64(0)
			for _, seg := range ch.SegmentsMs {
				length += int64(seg)
			}
			if ms < length || i == len(m.Chunks)-1 || (isEnd && ms == length) {
				return chunks[i].StartTime.Add(time.Duration(ms) * time.Millisecond)
			}
			ms -= length
		}
		return time.Time{}
	}
	for i := range m.Songs {
		song := &m.Songs[i]
		id := fmt.Sprintf("song-%02d", i+1)
		res, err := dvr.ExtractRange(ctx, "", wall(song.StartMs, false), wall(song.EndMs, true), id)
		if err != nil {
			return fmt.Errorf("clip of %q: %w", song.Title, err)
		}
		thumb, err := dvr.EnsureClipThumbnail(ctx, id, res.Path, res.DurationSec, 0)
		if err != nil {
			return err
		}
		if err := errors.Join(
			copyFile(res.Path, filepath.Join(bundle, id+".mp4")),
			copyFile(thumb, filepath.Join(bundle, id+".jpg")),
		); err != nil {
			return err
		}
		song.Clip = &demo.Clip{VideoFile: id + ".mp4", ThumbnailFile: id + ".jpg", StartMs: song.StartMs, EndMs: song.EndMs, SizeBytes: res.SizeBytes}
	}
	return nil
}

func addDetection(path, bundle string, m *demo.Manifest) error {
	var result struct {
		Tags []string `json:"tags"`
	}
	if err := readJSON(path, &result); err != nil {
		return err
	}
	m.DetectionFile = "detection.json"
	return copyFile(path, filepath.Join(bundle, m.DetectionFile))
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func writeZip(dir, path string) (sum string, size int64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, err
	}
	out, err := os.Create(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	hash := sha256.New()
	zw := zip.NewWriter(io.MultiWriter(out, hash))
	for _, e := range entries {
		// Stored, not deflated: video does not get smaller.
		w, err := zw.CreateHeader(&zip.FileHeader{Name: e.Name(), Method: zip.Store})
		if err != nil {
			return "", 0, err
		}
		in, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", 0, err
		}
		_, err = io.Copy(w, in)
		in.Close()
		if err != nil {
			return "", 0, err
		}
	}
	if err := zw.Close(); err != nil {
		return "", 0, err
	}
	info, err := out.Stat()
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), info.Size(), nil
}

func report(m demo.Manifest, loopMs int64, path, sum string, size int64) {
	var tags []string
	for _, s := range m.Songs {
		for _, p := range s.Players {
			tags = append(tags, p.RawTag)
		}
	}
	for _, a := range m.Annotations {
		tags = append(tags, a.RawTags...)
	}
	slices.Sort(tags)
	tags = slices.DeleteFunc(slices.Compact(tags), func(t string) bool { return t == "" })
	fmt.Printf("\nWrote %s (%.0f MB): %s of footage, %d songs.\n", path, float64(size)/1e6, time.Duration(loopMs)*time.Millisecond, len(m.Songs))
	fmt.Printf("Player tags that will be public: %s\n", strings.Join(tags, ", "))
	fmt.Printf("SHA-256: %s\n", sum)
}
