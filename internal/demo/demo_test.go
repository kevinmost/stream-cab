package demo

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

func testFiles(t *testing.T) map[string][]byte {
	t.Helper()
	m := Manifest{
		Version:   ManifestVersion,
		ViewerTag: "NAXY#7510",
		GameType:  "piu_phoenix_2",
		Songs: []Song{{
			StartMs: 10_000, EndMs: 200_000, Title: "Gargoyle",
			Players: []cloudstore.DVRSongPlayer{{RawTag: "NAXY#7510", Side: 1, Chart: "S21", Score: 946_000}},
			Clip:    &Clip{VideoFile: "song-0.mp4", ThumbnailFile: "song-0.jpg", StartMs: 10_000, EndMs: 200_000, SizeBytes: 4},
		}},
		Annotations: []Annotation{{StartMs: 5_000, EndMs: 200_000, Side: 1, RawTags: []string{"NAXY#7510"}}},
	}
	files := map[string][]byte{"song-0.mp4": []byte("clip"), "song-0.jpg": []byte("thumb")}
	for _, gen := range []string{"a", "b"} {
		ch := Chunk{
			ID: "chunk-" + gen, Filename: gen + ".mkv", SizeBytes: 1000, Generation: gen,
			SpriteFile: "sprite-" + gen + ".jpg", SpriteCols: 10, SpriteRows: 3, SpriteTileW: 240, SpriteTileH: 136,
			SpriteIntervalSec: 5, SpriteFrames: 25,
			WaveformPeaks: bytes.Repeat([]byte{9}, 246), WaveformIntervalMs: 500,
		}
		files[InitFile(gen)] = []byte("init")
		files[ch.SpriteFile] = []byte("sprite")
		for i := range 30 {
			ch.SegmentsMs = append(ch.SegmentsMs, 4100)
			files[SegmentFile(gen, i)] = []byte("segment")
		}
		m.Chunks = append(m.Chunks, ch)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	files[ManifestName] = raw
	return files
}

func testBundle(t *testing.T) *Bundle {
	t.Helper()
	dir := t.TempDir()
	for name, data := range testFiles(t) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := Load(dir, "rev")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// segmentAt lists each published segment by its media sequence number.
func segmentsBySeq(tl cloudstore.CabTimeline) map[int64]string {
	out := map[int64]string{}
	seq := tl.HLSMediaSequence
	for _, g := range tl.HLSGenerations {
		at := g.StartTime
		for i, ms := range g.DurationsMs {
			out[seq] = at.Format(time.RFC3339Nano) + " " + SegmentFile(g.ID, g.FirstSeq+i)
			at = at.Add(time.Duration(ms) * time.Millisecond)
			seq++
		}
	}
	return out
}

func TestTimelineIsAStableLiveRecording(t *testing.T) {
	b := testBundle(t)
	start := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, phase := range []time.Duration{0, b.LoopDuration() / 2} {
		prev := map[int64]string{}
		prevDisc := int64(0)
		var prevGen time.Time
		for step := range 900 {
			now := start.Add(time.Duration(step) * 1700 * time.Millisecond)
			tl, songs := b.Timeline(now, phase)
			if len(tl.Chunks) == 0 || len(tl.Chunks) != len(tl.HLSGenerations) {
				t.Fatalf("%v: %d chunks, %d generations", now, len(tl.Chunks), len(tl.HLSGenerations))
			}
			last := tl.Chunks[len(tl.Chunks)-1]
			// The newest segment is up to one segment behind, or nearly two just after a chunk starts.
			if lag := now.Sub(last.EndTime); lag < publishDelay || lag > publishDelay+4100*time.Millisecond {
				t.Fatalf("%v: live edge is %v behind", now, lag)
			}
			for i := 1; i < len(tl.Chunks); i++ {
				if !tl.Chunks[i].StartTime.Equal(tl.Chunks[i-1].EndTime) {
					t.Fatalf("%v: gap between chunks %d and %d", now, i-1, i)
				}
				if tl.Chunks[i-1].Live {
					t.Fatalf("%v: only the last chunk can be live", now)
				}
			}
			segs := segmentsBySeq(tl)
			overlap := 0
			for seq, seg := range segs {
				if old, ok := prev[seq]; ok {
					overlap++
					if old != seg {
						t.Fatalf("%v: segment %d changed from %q to %q", now, seq, old, seg)
					}
				}
			}
			if step > 0 && overlap == 0 {
				t.Fatalf("%v: playlist shares nothing with the one before it", now)
			}
			if gen := tl.HLSGenerations[0].StartTime; step > 0 && !gen.Equal(prevGen) && tl.HLSDiscontinuitySequence != prevDisc+1 {
				t.Fatalf("%v: discontinuity sequence went from %d to %d", now, prevDisc, tl.HLSDiscontinuitySequence)
			}
			prev, prevDisc, prevGen = segs, tl.HLSDiscontinuitySequence, tl.HLSGenerations[0].StartTime

			for _, song := range songs {
				if song.EndTime.After(last.EndTime.Add(4100*time.Millisecond)) || song.StartTime.Before(tl.Chunks[0].StartTime) {
					t.Fatalf("%v: song %v–%v is outside the recording", now, song.StartTime, song.EndTime)
				}
			}
			if last.SpriteFrames < 1 || (last.Live && last.SpriteFrames > int(last.DurationSec/5)+1) {
				t.Fatalf("%v: live chunk of %vs shows %d frames", now, last.DurationSec, last.SpriteFrames)
			}
		}
	}
}

func TestTimelineRepeatsSongs(t *testing.T) {
	b := testBundle(t)
	_, songs := b.Timeline(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), 0)
	if len(songs) < 7 {
		t.Fatalf("got %d songs in 35 minutes of a 4 minute loop", len(songs))
	}
	if gap := songs[1].StartTime.Sub(songs[0].StartTime); gap != b.LoopDuration() {
		t.Fatalf("songs repeat every %v, want %v", gap, b.LoopDuration())
	}
}

func TestOpenOnlyServesManifestFiles(t *testing.T) {
	b := testBundle(t)
	if err := os.WriteFile(filepath.Join(b.dir, "other.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := b.Open("song-0.mp4")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, name := range []string{"other.mp4", "manifest.json", "../song-0.mp4", ""} {
		if _, err := b.Open(name); err == nil {
			t.Errorf("Open(%q) succeeded", name)
		}
	}
}

func TestLoadRejectsBadBundles(t *testing.T) {
	for name, change := range map[string]func(dir string, m *Manifest){
		"missing segment":     func(dir string, _ *Manifest) { os.Remove(filepath.Join(dir, SegmentFile("b", 3))) },
		"path in file name":   func(_ string, m *Manifest) { m.Chunks[0].SpriteFile = "../x.jpg" },
		"song past the end":   func(_ string, m *Manifest) { m.Songs[0].EndMs = 1 << 40 },
		"wrong version":       func(_ string, m *Manifest) { m.Version = 2 },
		"repeated footage":    func(_ string, m *Manifest) { m.Chunks[1].Generation = "a" },
		"zero-length segment": func(_ string, m *Manifest) { m.Chunks[0].SegmentsMs[0] = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			b := testBundle(t)
			m := b.Manifest
			change(b.dir, &m)
			raw, _ := json.Marshal(m)
			if err := os.WriteFile(filepath.Join(b.dir, ManifestName), raw, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(b.dir, "rev"); err == nil {
				t.Fatal("Load succeeded")
			}
		})
	}
}

func zipFiles(t *testing.T, files map[string][]byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestSourceDownloadsOnce(t *testing.T) {
	archive, sum := zipFiles(t, testFiles(t))
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	cache := t.TempDir()
	old := filepath.Join(cache, hex.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	src := Source{URL: srv.URL, SHA256: sum, CacheDir: cache}
	for range 2 {
		b, err := src.Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if b.Rev != sum[:12] {
			t.Fatalf("rev = %q", b.Rev)
		}
	}
	if hits != 1 {
		t.Fatalf("downloaded %d times, want once", hits)
	}
	entries, _ := os.ReadDir(cache)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{sum}) {
		t.Fatalf("cache holds %v, want only the new bundle", names)
	}
}

func TestSourceRejectsBadDownloads(t *testing.T) {
	good, goodSum := zipFiles(t, testFiles(t))
	escaping, escapingSum := zipFiles(t, map[string][]byte{"../escaped.json": []byte("{}")})
	for name, tc := range map[string]struct {
		body []byte
		sum  string
	}{
		"wrong checksum": {good, escapingSum},
		"no checksum":    {good, ""},
		"path traversal": {escaping, escapingSum},
		"not a zip":      {[]byte("hello"), goodSum},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			root := t.TempDir()
			cache := filepath.Join(root, "cache")
			if _, err := (Source{URL: srv.URL, SHA256: tc.sum, CacheDir: cache}).Open(context.Background()); err == nil {
				t.Fatal("Open succeeded")
			}
			if entries, _ := os.ReadDir(cache); len(entries) != 0 {
				t.Fatalf("left %d files behind", len(entries))
			}
			if _, err := os.Stat(filepath.Join(root, "escaped.json")); err == nil {
				t.Fatal("wrote outside the cache")
			}
		})
	}
}
