package cloudserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/gamedetect"
)

// --- Arcade Admin APIs ---

type adminArcadeView struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Timezone     string `json:"timezone"`
	TitlePrefix  string `json:"title_prefix"`
	CoAdminCount int    `json:"coadmin_count"`
}

func (s *Server) toAdminArcadeView(a cloudstore.Arcade) adminArcadeView {
	return adminArcadeView{
		Slug:         a.Slug,
		Name:         a.Name,
		Timezone:     a.Timezone,
		TitlePrefix:  a.TitlePrefix,
		CoAdminCount: len(cloudstore.NormalizeIDs(a.AdminSubs)),
	}
}

type adminCabView struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	GameType          string    `json:"game_type,omitempty"`
	OBSCaptureSource  string    `json:"obs_capture_source,omitempty"`
	OBSSources        []string  `json:"obs_sources,omitempty"`
	AutoSaveDisabled  bool      `json:"auto_save_disabled,omitempty"`
	LowBitratePreview bool      `json:"low_bitrate_preview,omitempty"`
	SetupGameSkipped  bool      `json:"setup_game_skipped,omitempty"`
	Online            bool      `json:"online"`
	OBSConnected      bool      `json:"obs_connected"`
	RecordingActive   bool      `json:"recording_active"`
	SplitSupported    bool      `json:"split_supported"`
	RecordingError    string    `json:"recording_error,omitempty"`
	DVRChunkCount     int       `json:"dvr_chunk_count"`
	DVRRetentionHours int       `json:"dvr_retention_hours"`
	DVRSpanSec        float64   `json:"dvr_span_sec"`
	OBSVersion        string    `json:"obs_version,omitempty"`
	DaemonVersion     string    `json:"daemon_version,omitempty"`
	LastSeenAt        time.Time `json:"last_seen_at"`
	cabLimitsView
	cabControlView
}

type adminPlayerView struct {
	UserSub       string            `json:"user_sub"`
	DisplayName   string            `json:"display_name"`
	Role          string            `json:"role"`   // player, admin, owner, or super_admin
	Status        string            `json:"status"` // none, pending, approved, or blocked
	AutoSave      bool              `json:"auto_save"`
	LiveView      bool              `json:"live_view"`
	LiveViewLevel string            `json:"live_view_level"`
	RequestedAt   *time.Time        `json:"requested_at,omitempty"`
	GameTags      map[string]string `json:"game_tags,omitempty"`
}

func arcadeRole(arcade cloudstore.Arcade, sub string, superAdmins []string) string {
	switch {
	case arcade.IsOwner(sub, nil):
		return "owner"
	case arcade.CanAdmin(sub, nil):
		return "admin"
	case arcade.CanAdmin(sub, superAdmins):
		return "super_admin"
	default:
		return "player"
	}
}

func toAdminPlayerView(p cloudstore.ArcadeProfile, role string) adminPlayerView {
	access := p.Access
	if role != "player" {
		access = fullAccess
	}
	av := toAccessView(access)
	v := adminPlayerView{
		UserSub: p.UserSub, DisplayName: strings.TrimSpace(p.DisplayName), Role: role,
		Status: av.Status, AutoSave: av.AutoSave, LiveView: av.LiveView, LiveViewLevel: av.LiveViewLevel, GameTags: p.GameTags,
	}
	if !p.Access.RequestedAt.IsZero() {
		v.RequestedAt = &p.Access.RequestedAt
	}
	if v.DisplayName == "" {
		v.DisplayName = "Unnamed player"
	}
	return v
}

// adminPlayers lists everyone an admin can manage. People who only opened the page are left out.
func (s *Server) adminPlayers(ctx context.Context, arcade cloudstore.Arcade, profiles []cloudstore.ArcadeProfile) []adminPlayerView {
	superAdmins := s.superAdminSubs(ctx)
	out := []adminPlayerView{}
	listed := map[string]bool{}
	for _, p := range profiles {
		v := toAdminPlayerView(p, arcadeRole(arcade, p.UserSub, superAdmins))
		listed[p.UserSub] = true
		if v.Role != "player" || v.Status != "none" || len(v.GameTags) > 0 {
			out = append(out, v)
		}
	}
	for _, sub := range cloudstore.NormalizeIDs(append([]string{arcade.OwnerSub}, arcade.AdminSubs...)) {
		if !listed[sub] {
			out = append(out, toAdminPlayerView(cloudstore.ArcadeProfile{UserSub: sub}, arcadeRole(arcade, sub, superAdmins)))
		}
	}
	return out
}

type adminUnmappedTagView struct {
	GameType   string    `json:"game_type"`
	Tag        string    `json:"tag"`
	LastSeenAt time.Time `json:"last_seen_at"`
	CabName    string    `json:"cab_name"`
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required."})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), arcade.Slug)
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("ListCabsByArcade failed in admin overview", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cabs."})
		return
	}

	_ = s.resolveArcadeDisplayName(r.Context(), arcade.Slug, u.GoogleSub, true)
	profiles, err := s.store.ListArcadeProfiles(r.Context(), arcade.Slug)
	if err != nil {
		if isRequestCanceled(r, err) {
			return
		}
		s.cfg.Logger.Error("ListArcadeProfiles failed in admin overview", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load players."})
		return
	}
	now := time.Now().UTC()
	activeUntil := now.Add(s.cfg.ActiveWindow)

	adminCabs := make([]adminCabView, 0)
	unmappedByKey := map[string]adminUnmappedTagView{}
	for _, c := range cabs {
		if err := s.store.TouchCabActivity(r.Context(), c.ID, activeUntil); err != nil && !isRequestCanceled(r, err) {
			s.cfg.Logger.Warn("TouchCabActivity failed in admin overview", "arcade", arcade.Slug, "cab_id", c.ID, "err", err)
		}
		if c.GameType != "" {
			if tl, tlErr := s.store.GetCabTimeline(r.Context(), c.ID); tlErr == nil {
				for _, ann := range tl.Annotations {
					for _, rt := range ann.RawTags {
						normTag := gamedetect.NormalizeGameTag(rt)
						if normTag == "" {
							continue
						}
						matched := false
						for _, p := range profiles {
							if cfgTag := p.GameTags[c.GameType]; cfgTag != "" && gamedetect.TagsMatch(cfgTag, normTag) {
								matched = true
								break
							}
						}
						if matched {
							continue
						}
						key := c.GameType + "|" + normTag
						existing, ok := unmappedByKey[key]
						if !ok || ann.EndTime.After(existing.LastSeenAt) {
							unmappedByKey[key] = adminUnmappedTagView{
								GameType:   c.GameType,
								Tag:        normTag,
								LastSeenAt: ann.EndTime.UTC(),
								CabName:    c.Name,
							}
						}
					}
				}
			}
		}
		adminCabs = append(adminCabs, adminCabView{
			ID:                c.ID,
			Name:              c.Name,
			GameType:          c.GameType,
			OBSCaptureSource:  c.OBSCaptureSource,
			OBSSources:        c.OBSSources,
			AutoSaveDisabled:  c.AutoSaveDisabled,
			LowBitratePreview: c.LowBitratePreview,
			SetupGameSkipped:  c.SetupGameSkipped,
			Online:            c.Online(now),
			OBSConnected:      c.OBSConnected,
			RecordingActive:   c.RecordingActive,
			SplitSupported:    c.SplitSupported,
			RecordingError:    c.RecordingError,
			DVRChunkCount:     c.DVRChunkCount,
			DVRRetentionHours: c.DVRRetentionHours,
			DVRSpanSec:        c.DVRSpanSec,
			OBSVersion:        c.OBSVersion,
			DaemonVersion:     c.DaemonVersion,
			LastSeenAt:        c.LastSeenAt,
			cabLimitsView:     toCabLimitsView(c, now),
			cabControlView:    toCabControlView(c),
		})
	}

	recentUnmapped := make([]adminUnmappedTagView, 0, len(unmappedByKey))
	for _, item := range unmappedByKey {
		recentUnmapped = append(recentUnmapped, item)
	}
	sort.Slice(recentUnmapped, func(i, j int) bool {
		return recentUnmapped[i].LastSeenAt.After(recentUnmapped[j].LastSeenAt)
	})

	isArcadeOwner := s.isArcadeOwner(r.Context(), arcade, u.GoogleSub)
	invites := []cloudstore.InviteCode{}
	if isArcadeOwner {
		loaded, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteArcadeCoAdmin, arcade.Slug)
		if err != nil {
			s.cfg.Logger.Warn("ListInviteCodes failed in admin overview", "arcade", arcade.Slug, "err", err)
		} else if loaded != nil {
			invites = loaded
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade":                 s.toAdminArcadeView(arcade),
		"is_arcade_owner":        isArcadeOwner,
		"server_version":         s.cfg.ServerVersion,
		"desired_daemon_version": s.desiredDaemonVersion(),
		"public_url":             s.cfg.PublicBaseURL,
		"supported_games":        gamedetect.SupportedGames(),
		"players":                s.adminPlayers(r.Context(), arcade, profiles),
		"recent_unmapped_tags":   recentUnmapped,
		"coadmin_invites":        invites,
		"cabs":                   adminCabs,
	})
}

func (s *Server) handleAdminAddArcadeAdmin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	var req struct {
		UserSub string `json:"user_sub"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	targetSub := strings.TrimSpace(req.UserSub)
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if targetSub != strings.TrimSpace(arcade.OwnerSub) {
		if _, err := s.store.UpdateArcade(r.Context(), arcade.Slug, func(a *cloudstore.Arcade) error {
			a.AdminSubs = cloudstore.NormalizeIDs(append(a.AdminSubs, targetSub))
			return nil
		}); err != nil {
			s.cfg.Logger.Error("UpdateArcade failed adding admin", "arcade", arcade.Slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to add arcade admin."})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRemoveArcadeAdmin(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("userSub"))
	if targetSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if targetSub == strings.TrimSpace(arcade.OwnerSub) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cannot remove the arcade owner."})
		return
	}
	if _, err := s.store.UpdateArcade(r.Context(), arcade.Slug, func(a *cloudstore.Arcade) error {
		next := make([]string, 0, len(a.AdminSubs))
		for _, sub := range cloudstore.NormalizeIDs(a.AdminSubs) {
			if sub != targetSub {
				next = append(next, sub)
			}
		}
		a.AdminSubs = next
		return nil
	}); err != nil {
		s.cfg.Logger.Error("UpdateArcade failed removing admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove arcade admin."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		Name        string  `json:"name"`
		Timezone    string  `json:"timezone"`
		TitlePrefix *string `json:"title_prefix"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	var (
		newName   string
		newTZ     string
		newPrefix *string
	)
	if name := strings.TrimSpace(req.Name); name != "" {
		if len([]rune(name)) > 80 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be 80 characters or fewer."})
			return
		}
		newName = name
	}
	if tz := strings.TrimSpace(req.Timezone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid timezone %q.", tz)})
			return
		}
		newTZ = tz
	}
	if req.TitlePrefix != nil {
		prefix := strings.TrimSpace(*req.TitlePrefix)
		if prefix == "" {
			prefix = defaultTitlePrefix
		}
		if len([]rune(prefix)) > 60 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title prefix must be 60 characters or fewer."})
			return
		}
		newPrefix = &prefix
	}

	updated, err := s.store.UpdateArcade(r.Context(), arcade.Slug, func(a *cloudstore.Arcade) error {
		if newName != "" {
			a.Name = newName
		}
		if newTZ != "" {
			a.Timezone = newTZ
		}
		if newPrefix != nil {
			a.TitlePrefix = *newPrefix
		}
		return nil
	})
	if err != nil {
		s.cfg.Logger.Error("UpdateArcade failed in update settings", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save arcade settings."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toAdminArcadeView(updated),
	})
}

func (s *Server) handleAdminCreateCoAdminInvite(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	label := strings.TrimSpace(req.Label)
	if len([]rune(label)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite label must be 80 characters or fewer."})
		return
	}
	inv, err := s.createUniqueInvite(r.Context(), cloudstore.InviteCode{
		Kind:         cloudstore.InviteArcadeCoAdmin,
		ArcadeSlug:   arcade.Slug,
		Label:        label,
		CreatedBySub: u.GoogleSub,
	})
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed for co-admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create co-admin invite."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handleAdminDeleteCoAdminInvite(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only the arcade owner can manage arcade admins."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && (inv.Kind != cloudstore.InviteArcadeCoAdmin || !strings.EqualFold(inv.ArcadeSlug, arcade.Slug))) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed on co-admin delete", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite code."})
		return
	}
	if err := s.store.DeleteInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
			return
		}
		s.cfg.Logger.Error("DeleteInviteCode failed for co-admin", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke co-admin invite."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminCreateCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}

	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in create cab", "arcade", arcade.Slug, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	req.ID = strings.ToLower(strings.TrimSpace(req.ID))
	req.Name = strings.TrimSpace(req.Name)
	if !validCabIDRe.MatchString(req.ID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab ID must be 2–49 lowercase letters, numbers, or hyphens (e.g. club-cab-1)."})
		return
	}
	if req.Name == "" {
		req.Name = req.ID
	}
	if _, err := s.store.GetCab(r.Context(), req.ID); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "A cab with that ID already exists."})
		return
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetCab failed on create check", "arcade", arcade.Slug, "cab_id", req.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check cab ID."})
		return
	}

	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate cab token", "arcade", arcade.Slug, "cab_id", req.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate cab token."})
		return
	}

	cab := cloudstore.Cab{
		ID:              req.ID,
		ArcadeSlug:      arcade.Slug,
		Name:            req.Name,
		DaemonTokenHash: crypto.HashToken(rawToken),
	}
	if err := s.store.UpsertCab(r.Context(), cab); err != nil {
		s.cfg.Logger.Error("UpsertCab failed on create", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save cab."})
		return
	}
	inv, err := s.createCabPairingInvite(r.Context(), arcade.Slug, cab.ID, u.GoogleSub)
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed for cab pairing", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create pairing code."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"cab":                cab,
		"cab_token":          rawToken,
		"pairing_code":       inv.Code,
		"pairing_expires_at": inv.ExpiresAt,
	})
}

func (s *Server) createCabPairingInvite(ctx context.Context, arcadeSlug, cabID, createdBySub string) (cloudstore.InviteCode, error) {
	return s.createUniqueInvite(ctx, cloudstore.InviteCode{
		Kind:         cloudstore.InviteCabPair,
		ArcadeSlug:   arcadeSlug,
		Label:        cabID,
		CreatedBySub: createdBySub,
		ExpiresAt:    time.Now().UTC().Add(pairCodeTTL),
	})
}

func (s *Server) handleAdminCreatePairingCode(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	u, _ := s.currentUser(r)
	inv, err := s.createCabPairingInvite(r.Context(), arcade.Slug, cab.ID, u.GoogleSub)
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed for cab re-pairing", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create pairing code."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"pairing_code": inv.Code,
		"expires_at":   inv.ExpiresAt,
	})
}

func (s *Server) authorizeCabAdmin(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, cloudstore.Cab, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return cloudstore.Arcade{}, cloudstore.Cab{}, false
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return arcade, cloudstore.Cab{}, false
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return arcade, cloudstore.Cab{}, false
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed during cab admin auth", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return arcade, cloudstore.Cab{}, false
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return arcade, cab, false
	}
	return arcade, cab, true
}

func (s *Server) handleAdminUpdateCab(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		Name              string  `json:"name"`
		GameType          *string `json:"game_type"`
		OBSCaptureSource  *string `json:"obs_capture_source"`
		AutoSaveDisabled  *bool   `json:"auto_save_disabled"`
		LowBitratePreview *bool   `json:"low_bitrate_preview"`
		SetupGameSkipped  *bool   `json:"setup_game_skipped"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		s.cfg.Logger.Warn("Invalid JSON in update cab", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	// Save only the submitted fields: cab may be stale by now, and writing it back whole could undo
	// a concurrent setting change or restore a rotated token.
	settings := cloudstore.CabSettings{
		AutoSaveDisabled:  req.AutoSaveDisabled,
		LowBitratePreview: req.LowBitratePreview,
		SetupGameSkipped:  req.SetupGameSkipped,
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		if len([]rune(name)) > 80 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cab name must be 80 characters or fewer."})
			return
		}
		cab.Name = name
		settings.Name = &name
	}
	if req.GameType != nil {
		gt := strings.ToLower(strings.TrimSpace(*req.GameType))
		if !gamedetect.IsValidGameType(gt) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unsupported game detection profile."})
			return
		}
		cab.GameType = gt
		settings.GameType = &gt
		if gt != "" && req.SetupGameSkipped == nil {
			f := false
			cab.SetupGameSkipped = false
			settings.SetupGameSkipped = &f
		}
	}
	if req.SetupGameSkipped != nil {
		cab.SetupGameSkipped = *req.SetupGameSkipped
	}
	if req.OBSCaptureSource != nil {
		src := strings.TrimSpace(*req.OBSCaptureSource)
		if len([]rune(src)) > 128 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "OBS capture source name must be 128 characters or fewer."})
			return
		}
		cab.OBSCaptureSource = src
		settings.OBSCaptureSource = &src
	}
	if req.AutoSaveDisabled != nil {
		cab.AutoSaveDisabled = *req.AutoSaveDisabled
	}
	if req.LowBitratePreview != nil {
		cab.LowBitratePreview = *req.LowBitratePreview
	}
	err := s.store.UpdateCabSettings(r.Context(), cab.ID, settings)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("UpdateCabSettings failed", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update cab."})
		return
	}
	// The save already succeeded, so a failed re-read falls back to the loaded cab plus the edits.
	if stored, err := s.store.GetCab(r.Context(), cab.ID); err != nil {
		s.cfg.Logger.Warn("GetCab failed after update", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	} else {
		cab = stored
	}
	writeJSON(w, http.StatusOK, map[string]any{"cab": cab})
}

func (s *Server) handleAdminTestCabDetection(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	u, _ := s.currentUser(r)
	now := time.Now().UTC()
	if !cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	if !cab.OBSConnected {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "OBS is not connected on this cab."})
		return
	}
	if cab.GameType == "" || cab.OBSCaptureSource == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Select both a game profile and an OBS capture source first."})
		return
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     arcade.Slug,
		CabID:          cab.ID,
		Type:           "test_detection",
		RequestedBySub: u.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Waiting for cab daemon to sample OBS source…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(45 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for test_detection", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue detection test."})
		return
	}
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed for test_detection", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleAdminRestartCab(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	u, _ := s.currentUser(r)
	now := time.Now().UTC()
	if !cab.Online(now) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Cab daemon is offline."})
		return
	}
	pending, err := s.store.ListPendingCommandsByCab(r.Context(), cab.ID, now)
	if err != nil {
		s.cfg.Logger.Error("ListPendingCommandsByCab failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check pending commands."})
		return
	}
	for _, existing := range pending {
		if existing.Type == "restart" && existing.Status == cloudstore.CommandPending && (existing.ExpiresAt.IsZero() || !now.After(existing.ExpiresAt)) {
			s.cfg.Logger.Info("Reusing pending cab daemon restart",
				"arcade", arcade.Slug,
				"cab_id", cab.ID,
				"cmd_id", existing.ID,
				"requested_by", s.playerLogID(arcade.Slug, u.GoogleSub),
			)
			if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
				s.cfg.Logger.Warn("TouchCabActivity failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
			}
			writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(existing)})
			return
		}
	}
	cmd := cloudstore.Command{
		ID:             uuid.NewString(),
		ArcadeSlug:     arcade.Slug,
		CabID:          cab.ID,
		Type:           "restart",
		RequestedBySub: u.GoogleSub,
		Status:         cloudstore.CommandPending,
		StatusDetail:   "Waiting for cab daemon to start restart…",
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      now.Add(45 * time.Second),
	}
	if err := s.store.CreateCommand(r.Context(), cmd); err != nil {
		s.cfg.Logger.Error("CreateCommand failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to queue cab restart."})
		return
	}
	s.cfg.Logger.Info("Queued cab daemon restart",
		"arcade", arcade.Slug,
		"cab_id", cab.ID,
		"cmd_id", cmd.ID,
		"requested_by", s.playerLogID(arcade.Slug, u.GoogleSub),
	)
	if err := s.store.TouchCabActivity(r.Context(), cab.ID, now.Add(s.cfg.ActiveWindow)); err != nil && !isRequestCanceled(r, err) {
		s.cfg.Logger.Warn("TouchCabActivity failed for restart", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"command": toCommandView(cmd)})
}

func (s *Server) handleAdminSetGameTag(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	var req struct {
		UserSub  string `json:"user_sub"`
		GameType string `json:"game_type"`
		Tag      string `json:"tag"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	userSub := strings.TrimSpace(req.UserSub)
	gameType := strings.ToLower(strings.TrimSpace(req.GameType))
	if userSub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "user_sub is required."})
		return
	}
	if gameType == "" || !gamedetect.IsValidGameType(gameType) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Unsupported game_type."})
		return
	}
	tag := gamedetect.NormalizeGameTag(req.Tag)
	if len([]rune(tag)) > 32 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Game tag must be 32 characters or fewer."})
		return
	}
	if err := s.store.SetArcadeProfileGameTag(r.Context(), arcade.Slug, userSub, gameType, tag); err != nil {
		s.cfg.Logger.Error("SetArcadeProfileGameTag failed", "arcade", arcade.Slug, "player", s.playerLogID(arcade.Slug, userSub), "game_type", gameType, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save game tag mapping."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tag": tag})
}

// authorizePlayerAdmin loads the arcade and the player named in the path. Admins have full access
// already, so their entries cannot be changed until they stop being admins.
func (s *Server) authorizePlayerAdmin(w http.ResponseWriter, r *http.Request) (cloudstore.Arcade, string, bool) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return arcade, "", false
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return arcade, "", false
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return arcade, "", false
	}
	sub := strings.TrimSpace(r.PathValue("userSub"))
	if s.isArcadeAdmin(r.Context(), arcade, sub) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Remove their admin role first."})
		return arcade, "", false
	}
	return arcade, sub, true
}

var errPlayerNotApproved = errors.New("player is not approved")

func (s *Server) handleAdminUpdatePlayer(w http.ResponseWriter, r *http.Request) {
	arcade, sub, ok := s.authorizePlayerAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		Status        cloudstore.AccessStatus `json:"status"`
		AutoSave      *bool                   `json:"auto_save"`
		LiveView      *bool                   `json:"live_view"`
		LiveViewLevel *string                 `json:"live_view_level"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	if req.Status != "" && req.Status != cloudstore.AccessApproved && req.Status != cloudstore.AccessBlocked {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Status must be approved or blocked."})
		return
	}
	var parsedLevel cloudstore.LiveViewLevel
	if req.LiveViewLevel != nil {
		var ok bool
		parsedLevel, ok = cloudstore.ParseLiveViewLevel(strings.TrimSpace(*req.LiveViewLevel))
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Live view level must be none, anonymized, names, or full."})
			return
		}
	}
	_, err := s.store.UpdateArcadeProfileAccess(r.Context(), arcade.Slug, sub, func(a *cloudstore.PlayerAccess) error {
		if req.Status != "" && req.Status != a.Status {
			a.Status = req.Status
			if req.Status == cloudstore.AccessApproved {
				a.AutoSave = true
				a.SetLiveViewLevel(cloudstore.LiveViewAnonymized)
			} else {
				a.AutoSave = false
				a.SetLiveViewLevel(cloudstore.LiveViewNone)
			}
		}
		if a.Status != cloudstore.AccessApproved && (req.AutoSave != nil || req.LiveView != nil || req.LiveViewLevel != nil) {
			return errPlayerNotApproved
		}
		if req.AutoSave != nil {
			a.AutoSave = *req.AutoSave
		}
		if req.LiveViewLevel != nil {
			a.SetLiveViewLevel(parsedLevel)
		} else if req.LiveView != nil {
			if *req.LiveView {
				a.SetLiveViewLevel(cloudstore.LiveViewFull)
			} else {
				a.SetLiveViewLevel(cloudstore.LiveViewNone)
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, cloudstore.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Player not found."})
		return
	case errors.Is(err, errPlayerNotApproved):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Approve this player first."})
		return
	case err != nil:
		s.cfg.Logger.Error("UpdateArcadeProfileAccess failed", "arcade", arcade.Slug, "player", s.playerLogID(arcade.Slug, sub), "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to update player."})
		return
	}
	p, err := s.store.GetArcadeProfile(r.Context(), arcade.Slug, sub)
	if err != nil {
		s.cfg.Logger.Error("GetArcadeProfile failed after player update", "arcade", arcade.Slug, "player", s.playerLogID(arcade.Slug, sub), "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load player."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"player": toAdminPlayerView(p, "player")})
}

// handleAdminRemovePlayer takes away a player's access and linked game tags. They keep their name
// and clips, and may ask to join again.
func (s *Server) handleAdminRemovePlayer(w http.ResponseWriter, r *http.Request) {
	arcade, sub, ok := s.authorizePlayerAdmin(w, r)
	if !ok {
		return
	}
	_, err := s.store.UpdateArcadeProfileAccess(r.Context(), arcade.Slug, sub, func(a *cloudstore.PlayerAccess) error {
		*a = cloudstore.PlayerAccess{}
		return nil
	})
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Player not found."})
		return
	}
	var p cloudstore.ArcadeProfile
	if err == nil {
		p, err = s.store.GetArcadeProfile(r.Context(), arcade.Slug, sub)
	}
	for gameType := range p.GameTags {
		if err == nil {
			err = s.store.SetArcadeProfileGameTag(r.Context(), arcade.Slug, sub, gameType, "")
		}
	}
	if err != nil {
		s.cfg.Logger.Error("Removing player failed", "arcade", arcade.Slug, "player", s.playerLogID(arcade.Slug, sub), "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove player."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminRotateToken(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		s.cfg.Logger.Error("Failed to generate rotated cab token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to generate token."})
		return
	}
	err = s.store.SetCabTokenHash(r.Context(), cab.ID, crypto.HashToken(rawToken))
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("SetCabTokenHash failed on rotate token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to rotate token."})
		return
	}
	s.tunnels.Disconnect(cab.ID)
	u, _ := s.currentUser(r)
	inv, err := s.createCabPairingInvite(r.Context(), arcade.Slug, cab.ID, u.GoogleSub)
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed on rotate token", "arcade", arcade.Slug, "cab_id", cab.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Token rotated, but failed to create a pairing code. Generate one from the cab card."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cab_token":          rawToken,
		"pairing_code":       inv.Code,
		"pairing_expires_at": inv.ExpiresAt,
	})
}

func (s *Server) handleAdminDeleteCab(w http.ResponseWriter, r *http.Request) {
	arcade, ok := s.loadArcade(w, r)
	if !ok {
		return
	}
	u, authed := s.currentUser(r)
	if !authed {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isArcadeAdmin(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Arcade admin access required."})
		return
	}
	cabID := r.PathValue("cabId")
	cab, err := s.store.GetCab(r.Context(), cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && cab.ArcadeSlug != arcade.Slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetCab failed on delete", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load cab."})
		return
	}
	if err := s.store.DeleteCab(r.Context(), cabID); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Cab not found."})
			return
		}
		s.cfg.Logger.Error("DeleteCab failed", "arcade", arcade.Slug, "cab_id", cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete cab."})
		return
	}
	s.tunnels.Disconnect(cabID)
	s.cfg.Logger.Info("Deleted cab", "arcade", arcade.Slug, "cab_id", cabID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
