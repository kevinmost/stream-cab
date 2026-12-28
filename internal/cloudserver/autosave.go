package cloudserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

const (
	autoSaveSettleDelay = 45 * time.Second
	// autoSaveTailBuffer pads songs from daemons that do not pad the range themselves.
	autoSaveTailBuffer        = 5 * time.Second
	autoSaveFallbackChunkWait = 6 * time.Minute
	maxAutoSavedClipsPerUser  = 50
	maxAutoSaveClipTitleRunes = 100
)

func autoSaveClaimID(cabID, userSub string, songStart time.Time) string {
	return crypto.HashToken(fmt.Sprintf("autosave:%s:%s:%d", cabID, userSub, songStart.UTC().Unix()))
}

func latestSideTagInWindow(annotations []cloudstore.DVRAnnotation, side int, minEnd, maxStart time.Time) string {
	var (
		bestEnd time.Time
		bestTag string
	)
	for _, ann := range annotations {
		if ann.Side != side || len(ann.RawTags) == 0 || ann.RawTags[0] == "" {
			continue
		}
		if ann.StartTime.After(maxStart) || ann.EndTime.Before(minEnd) {
			continue
		}
		if bestTag == "" || ann.EndTime.After(bestEnd) {
			bestEnd = ann.EndTime
			bestTag = ann.RawTags[0]
		}
	}
	return bestTag
}

func resolveAutoSaveSongPlayers(song cloudstore.DVRSongAnnotation, annotations []cloudstore.DVRAnnotation) []cloudstore.DVRSongPlayer {
	out := make([]cloudstore.DVRSongPlayer, len(song.Players), max(2, len(song.Players)))
	copy(out, song.Players)
	bySide := make(map[int]int, len(out))
	for i, p := range out {
		if p.Side == 1 || p.Side == 2 {
			bySide[p.Side] = i
		}
	}

	for _, side := range []int{1, 2} {
		if idx, exists := bySide[side]; exists {
			// Side present on Stage Result, but OCR missed the tag.
			if out[idx].RawTag == "" {
				out[idx].RawTag = latestSideTagInWindow(annotations, side, song.StartTime.Add(-60*time.Second), song.EndTime)
			}
			continue
		}
		// Side absent from Stage Result: require an annotation spanning the song so a player who walked away earlier is not attributed.
		if tag := latestSideTagInWindow(annotations, side, song.SightedEnd(), song.StartTime.Add(15*time.Second)); tag != "" {
			out = append(out, cloudstore.DVRSongPlayer{
				RawTag: tag,
				Side:   side,
			})
		}
	}
	return out
}

// formatAutoSaveClipTitle returns a title such as "NOVA Gargoyle S21 946k AA+ RG". Keep it in
// sync with songClipTitle in web/src/lib/hub.ts.
func formatAutoSaveClipTitle(songTitle string, player cloudstore.DVRSongPlayer, fallbackPrefix string, clipStart time.Time, loc *time.Location) string {
	songTitle = strings.TrimSpace(songTitle)
	stats := strings.TrimSpace(strings.TrimSpace(player.Chart) + " " + gamedetect.FormatResultShort(player.Score, player.Plate))
	if songTitle == "" && stats == "" {
		return fmt.Sprintf("%s — %s", fallbackPrefix, clipStart.In(loc).Format("2006-01-02 3:04 PM"))
	}
	name, _, _ := strings.Cut(player.RawTag, "#")
	if name != "" {
		name += " "
	}
	if stats != "" {
		stats = " " + stats
	}
	// Shorten the song title rather than losing the result.
	room := maxAutoSaveClipTitleRunes - len([]rune(name+stats))
	if runes := []rune(songTitle); len(runes) > room {
		songTitle = strings.TrimSpace(string(runes[:max(0, room)]))
	}
	return strings.Join(strings.Fields(name+songTitle+stats), " ")
}

type autoSaveSongCandidate struct {
	song      cloudstore.DVRSongAnnotation
	clipStart time.Time
	clipEnd   time.Time
}

func (s *Server) isCabAutoSaveStamped(cabID string) bool {
	s.autoSaveStampMu.Lock()
	defer s.autoSaveStampMu.Unlock()
	return s.autoSaveStamped[cabID]
}

func (s *Server) markCabAutoSaveStamped(cabID string) {
	s.autoSaveStampMu.Lock()
	s.autoSaveStamped[cabID] = true
	s.autoSaveStampMu.Unlock()
}

func (s *Server) processAutoSaveSongs(ctx context.Context, cab cloudstore.Cab, tl cloudstore.CabTimeline, now time.Time) {
	if cab.GameType == "" || cab.AutoSaveDisabled {
		return
	}
	// Stamp legacy linked profiles once per process per cab even before any song is reported,
	// so the first song that ends after launch is not lost to a later stamp.
	needsStampPass := !s.isCabAutoSaveStamped(cab.ID)
	if !needsStampPass && (len(tl.Songs) == 0 || len(tl.Chunks) == 0) {
		return
	}
	now = now.UTC()

	var (
		earliestChunkStart time.Time
		latestChunkEnd     time.Time
	)
	for _, ch := range tl.Chunks {
		if ch.Live {
			// Wait for natural OBS chunk rollover rather than counting the live-edge preview
			// chunk and triggering a forced OBS split per auto-saved song.
			continue
		}
		cs := ch.StartTime.UTC()
		if cs.IsZero() {
			cs = ch.EndTime.UTC()
		}
		ce := ch.EndTime.UTC()
		if !cs.IsZero() && (earliestChunkStart.IsZero() || cs.Before(earliestChunkStart)) {
			earliestChunkStart = cs
		}
		if !ce.IsZero() && ce.After(latestChunkEnd) {
			latestChunkEnd = ce
		}
	}

	candidates := make([]autoSaveSongCandidate, 0, len(tl.Songs))
	if !latestChunkEnd.IsZero() {
		for _, song := range tl.Songs {
			if song.Outcome == cloudstore.SongOutcomeEndedEarly {
				continue
			}
			songStart := song.StartTime
			songEnd := song.EndTime
			if now.Sub(songEnd) < autoSaveSettleDelay {
				continue
			}
			targetEnd := songEnd
			if song.TailSec == 0 {
				targetEnd = songEnd.Add(autoSaveTailBuffer)
			}
			var clipEnd time.Time
			if !latestChunkEnd.Before(targetEnd) {
				clipEnd = targetEnd
			} else if (!cab.RecordingActive || now.Sub(songEnd) >= autoSaveFallbackChunkWait) && !latestChunkEnd.Before(song.SightedEnd()) {
				clipEnd = latestChunkEnd
			} else {
				// Wait for the next natural OBS chunk rollover.
				continue
			}
			clipStart := songStart
			if !earliestChunkStart.IsZero() && clipStart.Before(earliestChunkStart) {
				clipStart = earliestChunkStart
			}
			if clipEnd.Sub(clipStart) < time.Second {
				continue
			}
			candidates = append(candidates, autoSaveSongCandidate{
				song:      song,
				clipStart: clipStart,
				clipEnd:   clipEnd,
			})
		}
	}

	if len(candidates) == 0 && !needsStampPass {
		return
	}

	profiles, err := s.store.ListArcadeProfiles(ctx, cab.ArcadeSlug)
	if err != nil {
		s.cfg.Logger.Warn("ListArcadeProfiles failed during auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "err", err)
		return
	}
	linked := make([]cloudstore.ArcadeProfile, 0, len(profiles))
	hasMissingStamp := false
	for _, p := range profiles {
		if strings.TrimSpace(p.GameTags[cab.GameType]) == "" {
			continue
		}
		if p.GameTagLinkedAt[cab.GameType].IsZero() {
			hasMissingStamp = true
		}
		linked = append(linked, p)
	}
	if len(linked) == 0 {
		if needsStampPass {
			s.markCabAutoSaveStamped(cab.ID)
		}
		return
	}
	if len(candidates) == 0 && !hasMissingStamp {
		s.markCabAutoSaveStamped(cab.ID)
		return
	}

	arcade, err := s.store.GetArcade(ctx, cab.ArcadeSlug)
	if err != nil {
		s.cfg.Logger.Warn("GetArcade failed during auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "err", err)
		return
	}
	members, err := s.store.ListCabMembers(ctx, cab.ID)
	if err != nil {
		s.cfg.Logger.Warn("ListCabMembers failed during auto-save", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "err", err)
		return
	}
	superAdmins := s.superAdminSubs(ctx)
	approved := make(map[string]struct{}, len(members))
	for _, m := range members {
		if m.Status == cloudstore.MemberApproved {
			approved[m.UserSub] = struct{}{}
		}
	}

	eligible := make([]cloudstore.ArcadeProfile, 0, len(linked))
	stampFailed := false
	for _, p := range linked {
		if _, ok := approved[p.UserSub]; !ok && !arcade.CanAdmin(p.UserSub, superAdmins) {
			continue
		}
		if p.GameTagLinkedAt[cab.GameType].IsZero() {
			stampAt := now
			if p.AutoSaveSessions && !p.AutoSaveEnabledAt.IsZero() {
				stampAt = p.AutoSaveEnabledAt.UTC()
			}
			effective, err := s.store.EnsureArcadeProfileGameTagLinkedAt(ctx, cab.ArcadeSlug, p.UserSub, cab.GameType, stampAt)
			if err != nil {
				s.cfg.Logger.Warn("EnsureArcadeProfileGameTagLinkedAt failed", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "user_sub", p.UserSub, "err", err)
				stampFailed = true
				continue
			}
			nextLinked := make(map[string]time.Time, len(p.GameTagLinkedAt)+1)
			for k, v := range p.GameTagLinkedAt {
				nextLinked[k] = v
			}
			nextLinked[cab.GameType] = effective.UTC()
			p.GameTagLinkedAt = nextLinked
		}
		eligible = append(eligible, p)
	}
	if needsStampPass && !stampFailed {
		s.markCabAutoSaveStamped(cab.ID)
	}
	if len(candidates) == 0 || len(eligible) == 0 {
		return
	}

	loc := s.arcadeLocation(arcade)
	prefix := s.arcadeTitlePrefix(arcade)
	activeAutoCounts := make(map[string]int, len(eligible))

	countActiveAuto := func(userSub string) (int, bool) {
		if count, ok := activeAutoCounts[userSub]; ok {
			return count, true
		}
		existingClips, err := s.store.ListClipsByUserAndArcade(ctx, userSub, cab.ArcadeSlug, 200)
		if err != nil {
			s.cfg.Logger.Warn("ListClipsByUserAndArcade failed during auto-save cap check", "arcade", cab.ArcadeSlug, "user_sub", userSub, "err", err)
			return 0, false
		}
		count := 0
		for _, cl := range existingClips {
			if cl.AutoSaved && cl.ExpiresAt.After(now) {
				count++
			}
		}
		activeAutoCounts[userSub] = count
		return count, true
	}

	for _, cand := range candidates {
		players := resolveAutoSaveSongPlayers(cand.song, tl.Annotations)
		if len(players) == 0 {
			continue
		}
		songStart := cand.song.StartTime
		songEnd := cand.song.EndTime

		for _, prof := range eligible {
			linkedAt := prof.GameTagLinkedAt[cab.GameType]
			if linkedAt.IsZero() || !songEnd.After(linkedAt) {
				continue
			}
			var matched *cloudstore.DVRSongPlayer
			for i := range players {
				if players[i].RawTag != "" && gamedetect.TagsMatch(prof.GameTags[cab.GameType], players[i].RawTag) {
					matched = &players[i]
					break
				}
			}
			if matched == nil {
				continue
			}
			activeCount, ok := countActiveAuto(prof.UserSub)
			if !ok || activeCount >= maxAutoSavedClipsPerUser {
				continue
			}

			claimID := autoSaveClaimID(cab.ID, prof.UserSub, songStart)
			claimed, err := s.store.RecordAutoSaveClaim(ctx, claimID, now.Add(clipRetention))
			if err != nil {
				s.cfg.Logger.Warn("RecordAutoSaveClaim failed", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "user_sub", prof.UserSub, "err", err)
				continue
			}
			if !claimed {
				continue
			}

			clipID := uuid.NewString()
			title := formatAutoSaveClipTitle(cand.song.Title, *matched, prefix, cand.clipStart, loc)
			clip := cloudstore.Clip{
				ID:           clipID,
				ArcadeSlug:   cab.ArcadeSlug,
				CabID:        cab.ID,
				CabName:      cab.Name,
				UserSub:      prof.UserSub,
				Title:        title,
				StartTime:    cand.clipStart,
				EndTime:      cand.clipEnd,
				DurationSec:  cand.clipEnd.Sub(cand.clipStart).Seconds(),
				Status:       cloudstore.ClipStatusQueued,
				StatusDetail: "Auto-save queued — waiting for cab daemon…",
				AutoSaved:    true,
				CreatedAt:    now,
				UpdatedAt:    now,
				ExpiresAt:    now.Add(clipRetention),
			}
			if err := s.store.CreateClip(ctx, clip); err != nil {
				s.cfg.Logger.Warn("CreateClip failed for auto-save; rolling back claim", "arcade", cab.ArcadeSlug, "cab_id", cab.ID, "clip_id", clipID, "err", err)
				if delErr := s.store.DeleteAutoSaveClaim(ctx, claimID); delErr != nil {
					s.cfg.Logger.Warn("DeleteAutoSaveClaim rollback failed", "claim_id", claimID, "err", delErr)
				}
				continue
			}
			activeAutoCounts[prof.UserSub] = activeCount + 1
		}
	}
}
