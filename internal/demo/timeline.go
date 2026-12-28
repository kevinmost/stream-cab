package demo

import (
	"fmt"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

const (
	// timelineWindow is how much history the demo shows. Whole chunks are kept or dropped, as on a cab.
	timelineWindow = 35 * time.Minute
	// publishDelay is how far the newest segment trails the clock.
	publishDelay = 2 * time.Second
)

// TimelineSong is a song on the timeline plus its index in Manifest.Songs.
type TimelineSong struct {
	cloudstore.DVRSongAnnotation
	Index int
}

func msTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// Timeline returns what a cab playing this footage on repeat would have reported by now. phase
// shifts the footage, so that two cabs do not show the same picture. It is a pure function of its
// arguments: every visitor sees the same recording.
func (b *Bundle) Timeline(now time.Time, phase time.Duration) (cloudstore.CabTimeline, []TimelineSong) {
	edge := now.Add(-publishDelay).UnixMilli()
	oldest := edge - timelineWindow.Milliseconds()
	offset := phase.Milliseconds()

	tl := cloudstore.CabTimeline{UpdatedAt: now.UTC()}
	var songs []TimelineSong
	first := true
	for loop := floorDiv(oldest-offset, b.loopMs); loop*b.loopMs+offset < edge; loop++ {
		loopStart := loop*b.loopMs + offset
		for i := range b.Chunks {
			ch := &b.Chunks[i]
			start := loopStart + ch.startMs
			if start < oldest || start >= edge {
				continue
			}
			published, durationMs := 0, int64(0)
			for _, ms := range ch.SegmentsMs {
				if start+durationMs+int64(ms) > edge {
					break
				}
				durationMs += int64(ms)
				published++
			}
			if published == 0 {
				continue
			}
			if first {
				tl.HLSMediaSequence = loop*b.segments + ch.firstSegment
				tl.HLSDiscontinuitySequence = loop*int64(len(b.Chunks)) + int64(i)
				first = false
			}
			tl.HLSGenerations = append(tl.HLSGenerations, cloudstore.HLSGeneration{
				ID:          ch.Generation,
				StartTime:   msTime(start),
				DurationsMs: ch.SegmentsMs[:published],
			})
			tl.Chunks = append(tl.Chunks, ch.meta(loop, start, durationMs))
		}
		if first {
			continue
		}
		visibleFrom := tl.Chunks[0].StartTime.UnixMilli()
		for i, song := range b.Songs {
			if loopStart+song.StartMs < visibleFrom || loopStart+song.EndMs > edge {
				continue
			}
			ann := cloudstore.DVRSongAnnotation{
				StartTime: msTime(loopStart + song.StartMs),
				EndTime:   msTime(loopStart + song.EndMs),
				TailSec:   song.TailSec,
				Outcome:   song.Outcome,
				Title:     song.Title,
				Players:   song.Players,
			}
			tl.Songs = append(tl.Songs, ann)
			songs = append(songs, TimelineSong{DVRSongAnnotation: ann, Index: i})
		}
		for _, ann := range b.Annotations {
			start, end := loopStart+ann.StartMs, min(loopStart+ann.EndMs, edge)
			if start < visibleFrom || start >= edge {
				continue
			}
			tl.Annotations = append(tl.Annotations, cloudstore.DVRAnnotation{
				StartTime: msTime(start),
				EndTime:   msTime(end),
				Side:      ann.Side,
				RawTags:   ann.RawTags,
			})
		}
	}
	return tl, songs
}

// meta describes the first durationMs of the chunk, which is all of it once it is finished.
func (ch *Chunk) meta(loop, startMs, durationMs int64) cloudstore.DVRChunkMeta {
	frames := ch.SpriteFrames
	peaks := ch.WaveformPeaks
	live := durationMs < ch.durationMs
	if live {
		intervalMs := int64(ch.SpriteIntervalSec) * 1000
		frames = min(frames, int((durationMs+intervalMs-1)/intervalMs))
		peaks = peaks[:min(len(peaks), int(durationMs/int64(ch.WaveformIntervalMs)))]
	}
	return cloudstore.DVRChunkMeta{
		ID:                 fmt.Sprintf("%s-%d", ch.ID, loop),
		Filename:           ch.Filename,
		StartTime:          msTime(startMs),
		EndTime:            msTime(startMs + durationMs),
		DurationSec:        float64(durationMs) / 1000,
		SizeBytes:          ch.SizeBytes * durationMs / ch.durationMs,
		SpriteFile:         ch.SpriteFile,
		Live:               live,
		SpriteCols:         ch.SpriteCols,
		SpriteRows:         ch.SpriteRows,
		SpriteTileW:        ch.SpriteTileW,
		SpriteTileH:        ch.SpriteTileH,
		SpriteIntervalSec:  ch.SpriteIntervalSec,
		SpriteFrames:       frames,
		WaveformPeaks:      encodePeaks(peaks),
		WaveformIntervalMs: ch.WaveformIntervalMs,
	}
}
