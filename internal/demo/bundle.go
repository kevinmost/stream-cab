// Package demo loads the public demo's pre-processed footage and lays it out as an endless "live"
// recording. Everything is derived from the clock, so the server keeps no demo state at all.
package demo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

const (
	// ManifestName is the bundle file that describes all the others.
	ManifestName = "manifest.json"
	// ManifestVersion is the only manifest version this server reads.
	ManifestVersion = 1

	maxManifestBytes = 8 << 20
)

var (
	fileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}\.(json|mp4|m4s|jpg)$`)
	genIDRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,100}$`)
)

// Manifest describes one loop of footage. Times are milliseconds from the start of the loop.
type Manifest struct {
	Version int `json:"version"`
	// ViewerTag is the game tag of the player that a demo visitor plays as.
	ViewerTag   string       `json:"viewer_tag"`
	GameType    string       `json:"game_type"`
	Chunks      []Chunk      `json:"chunks"`
	Songs       []Song       `json:"songs"`
	Annotations []Annotation `json:"annotations"`
	// DetectionFile is a saved "Test Detection" result, if there is one.
	DetectionFile string `json:"detection_file,omitempty"`
}

// Chunk is one recording chunk with its HLS generation, filmstrip and waveform. Its length is the
// sum of its segment durations.
type Chunk struct {
	ID                 string `json:"id"`
	Filename           string `json:"filename"`
	SizeBytes          int64  `json:"size_bytes"`
	Generation         string `json:"generation"`
	SegmentsMs         []int  `json:"segments_ms"`
	SpriteFile         string `json:"sprite_file"`
	SpriteCols         int    `json:"sprite_cols"`
	SpriteRows         int    `json:"sprite_rows"`
	SpriteTileW        int    `json:"sprite_tile_w"`
	SpriteTileH        int    `json:"sprite_tile_h"`
	SpriteIntervalSec  int    `json:"sprite_interval_sec"`
	SpriteFrames       int    `json:"sprite_frames"`
	WaveformPeaks      []byte `json:"waveform_peaks"`
	WaveformIntervalMs int    `json:"waveform_interval_ms"`

	startMs, durationMs int64
	firstSegment        int64 // index of this chunk's first segment within the loop
}

// Song is one played song and the clip that was cut for it.
type Song struct {
	StartMs int64                      `json:"start_ms"`
	EndMs   int64                      `json:"end_ms"`
	TailSec float64                    `json:"tail_sec,omitempty"`
	Outcome string                     `json:"outcome,omitempty"`
	Title   string                     `json:"title"`
	Players []cloudstore.DVRSongPlayer `json:"players"`
	Clip    *Clip                      `json:"clip,omitempty"`
}

// Clip is a finished MP4 of a song.
type Clip struct {
	VideoFile     string `json:"video_file"`
	ThumbnailFile string `json:"thumbnail_file"`
	StartMs       int64  `json:"start_ms"`
	EndMs         int64  `json:"end_ms"`
	SizeBytes     int64  `json:"size_bytes"`
}

// Annotation is a span where player tags were on screen.
type Annotation struct {
	StartMs int64    `json:"start_ms"`
	EndMs   int64    `json:"end_ms"`
	Side    int      `json:"side,omitempty"`
	RawTags []string `json:"raw_tags"`
}

// Bundle is a validated manifest and the directory that holds its files.
type Bundle struct {
	Manifest
	// Rev changes whenever the footage does, so its file URLs can be cached forever.
	Rev string

	dir      string
	files    map[string]struct{}
	loopMs   int64
	segments int64
}

// SegmentFile returns the name of a media segment, as the cab daemon names them.
func SegmentFile(generation string, seq int) string {
	return fmt.Sprintf("seg-%s-%06d.m4s", generation, seq)
}

// InitFile returns the name of a generation's init segment, as the cab daemon names them.
func InitFile(generation string) string {
	return "init-" + generation + ".mp4"
}

// Load reads and checks a bundle directory. rev identifies this version of the footage.
func Load(dir, rev string) (*Bundle, error) {
	path := filepath.Join(dir, ManifestName)
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxManifestBytes {
		return nil, errors.New("demo manifest is too large")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b := &Bundle{Rev: rev, dir: dir, files: make(map[string]struct{})}
	if err := json.Unmarshal(raw, &b.Manifest); err != nil {
		return nil, fmt.Errorf("parse demo manifest: %w", err)
	}
	if err := b.index(); err != nil {
		return nil, fmt.Errorf("invalid demo bundle: %w", err)
	}
	return b, nil
}

func (b *Bundle) addFile(name string) error {
	if !fileNameRe.MatchString(name) {
		return fmt.Errorf("bad file name %q", name)
	}
	info, err := os.Lstat(filepath.Join(b.dir, name))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("%s is empty or not a regular file", name)
	}
	b.files[name] = struct{}{}
	return nil
}

func (b *Bundle) index() error {
	if b.Version != ManifestVersion {
		return fmt.Errorf("manifest version is %d, want %d", b.Version, ManifestVersion)
	}
	if len(b.Chunks) == 0 {
		return errors.New("no chunks")
	}
	generations := make(map[string]struct{}, len(b.Chunks))
	for i := range b.Chunks {
		ch := &b.Chunks[i]
		if !genIDRe.MatchString(ch.ID) || !genIDRe.MatchString(ch.Generation) {
			return fmt.Errorf("chunk %d has a bad ID", i)
		}
		if _, dup := generations[ch.Generation]; dup {
			return fmt.Errorf("chunk %d repeats generation %s", i, ch.Generation)
		}
		generations[ch.Generation] = struct{}{}
		if len(ch.SegmentsMs) == 0 || ch.SpriteIntervalSec <= 0 || ch.WaveformIntervalMs <= 0 {
			return fmt.Errorf("chunk %d is incomplete", i)
		}
		ch.startMs, ch.firstSegment = b.loopMs, b.segments
		if err := b.addFile(InitFile(ch.Generation)); err != nil {
			return err
		}
		for seq, ms := range ch.SegmentsMs {
			if ms <= 0 {
				return fmt.Errorf("chunk %d segment %d has no duration", i, seq)
			}
			if err := b.addFile(SegmentFile(ch.Generation, seq)); err != nil {
				return err
			}
			ch.durationMs += int64(ms)
		}
		if err := b.addFile(ch.SpriteFile); err != nil {
			return err
		}
		b.loopMs += ch.durationMs
		b.segments += int64(len(ch.SegmentsMs))
	}
	for i, song := range b.Songs {
		if song.StartMs < 0 || song.EndMs <= song.StartMs || song.EndMs > b.loopMs {
			return fmt.Errorf("song %d is outside the recording", i)
		}
		if c := song.Clip; c != nil {
			if c.StartMs < 0 || c.EndMs <= c.StartMs || c.EndMs > b.loopMs {
				return fmt.Errorf("the clip of song %d is outside the recording", i)
			}
			if err := errors.Join(b.addFile(c.VideoFile), b.addFile(c.ThumbnailFile)); err != nil {
				return err
			}
		}
	}
	for i, ann := range b.Annotations {
		if ann.StartMs < 0 || ann.EndMs < ann.StartMs || ann.EndMs > b.loopMs {
			return fmt.Errorf("annotation %d is outside the recording", i)
		}
	}
	if b.DetectionFile != "" {
		return b.addFile(b.DetectionFile)
	}
	return nil
}

// LoopDuration is how long the footage runs before it repeats.
func (b *Bundle) LoopDuration() time.Duration {
	return time.Duration(b.loopMs) * time.Millisecond
}

// Open opens one of the files the manifest names, and nothing else.
func (b *Bundle) Open(name string) (*os.File, error) {
	if _, ok := b.files[name]; !ok {
		return nil, os.ErrNotExist
	}
	return os.Open(filepath.Join(b.dir, name))
}

// ContentType returns the media type of a bundle file.
func ContentType(name string) string {
	switch ext := name[strings.LastIndexByte(name, '.')+1:]; ext {
	case "mp4":
		return "video/mp4"
	case "m4s":
		return "video/iso.segment"
	case "jpg":
		return "image/jpeg"
	default:
		return "application/json"
	}
}
