package cloudserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

// --- Directory & Platform APIs ---

type arcadeSummaryView struct {
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Timezone    string    `json:"timezone"`
	TitlePrefix string    `json:"title_prefix"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
}

func (s *Server) toArcadeSummary(a cloudstore.Arcade) arcadeSummaryView {
	return arcadeSummaryView{
		Slug:        a.Slug,
		Name:        a.Name,
		Timezone:    a.Timezone,
		TitlePrefix: a.TitlePrefix,
		CreatedAt:   a.CreatedAt,
	}
}

func (s *Server) handleDirectoryLookup(w http.ResponseWriter, r *http.Request) {
	if !s.directoryLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many lookup requests. Please slow down."})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	if isDemoSlug(slug) && s.demo.Load() != nil {
		writeJSON(w, http.StatusOK, map[string]any{"slug": demoSlug, "name": demoArcadeName})
		return
	}
	if cloudstore.IsReservedSlug(slug) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	a, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed in directory lookup", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up arcade."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"slug": a.Slug,
		"name": a.Name,
	})
}

func (s *Server) handlePlatformMe(w http.ResponseWriter, r *http.Request) {
	superSubs, err := s.store.ListSuperAdminSubs(r.Context())
	if err != nil {
		s.cfg.Logger.Error("ListSuperAdminSubs failed in platform/me", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load platform configuration."})
		return
	}
	needsBootstrap := len(superSubs) == 0
	if needsBootstrap {
		if _, _, bootErr := s.ensureBootstrapSuperAdminInvite(r.Context(), false); bootErr != nil {
			s.cfg.Logger.Warn("ensureBootstrapSuperAdminInvite failed in platform/me", "err", bootErr)
		}
	}

	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    false,
			"oauth_configured": s.oauthConfigured(),
			"needs_bootstrap":  needsBootstrap,
		})
		return
	}

	isSuper := slices.ContainsFunc(superSubs, func(id string) bool {
		return strings.TrimSpace(id) == strings.TrimSpace(u.GoogleSub)
	})
	myArcadesRaw, err := s.store.ListArcadesByAdminSub(r.Context(), u.GoogleSub)
	if err != nil {
		s.cfg.Logger.Error("ListArcadesByAdminSub failed in platform/me", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcades."})
		return
	}
	myArcades := make([]arcadeSummaryView, 0, len(myArcadesRaw))
	for _, a := range myArcadesRaw {
		myArcades = append(myArcades, s.toArcadeSummary(a))
	}

	resp := map[string]any{
		"authenticated":    true,
		"oauth_configured": s.oauthConfigured(),
		"needs_bootstrap":  needsBootstrap,
		"user": map[string]any{
			"sub": u.GoogleSub,
		},
		"is_super_admin": isSuper,
		"my_arcades":     myArcades,
	}
	if isSuper {
		allRaw, err := s.store.ListArcades(r.Context())
		if err != nil {
			s.cfg.Logger.Error("ListArcades failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load all arcades."})
			return
		}
		allArcades := make([]arcadeSummaryView, 0, len(allRaw))
		for _, a := range allRaw {
			allArcades = append(allArcades, s.toArcadeSummary(a))
		}
		resp["all_arcades"] = allArcades
		resp["super_admin_subs"] = superSubs

		createInvites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteArcadeCreate, "")
		if err != nil {
			s.cfg.Logger.Error("ListInviteCodes(arcade_create) failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite codes."})
			return
		}
		superInvites, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteSuperAdmin, "")
		if err != nil {
			s.cfg.Logger.Error("ListInviteCodes(super_admin) failed in platform/me", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load invite codes."})
			return
		}
		invites := make([]cloudstore.InviteCode, 0, len(createInvites)+len(superInvites))
		invites = append(invites, createInvites...)
		invites = append(invites, superInvites...)
		slices.SortFunc(invites, func(a, b cloudstore.InviteCode) int {
			if !a.CreatedAt.Equal(b.CreatedAt) {
				if a.CreatedAt.After(b.CreatedAt) {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Code, b.Code)
		})
		resp["invite_codes"] = invites
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePlatformSlugCheck(w http.ResponseWriter, r *http.Request) {
	if !s.directoryLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests. Please slow down."})
		return
	}
	if _, ok := s.currentUser(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	slug, err := validateNewSlug(r.URL.Query().Get("slug"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     err.Error(),
		})
		return
	}
	_, err = s.store.GetArcade(r.Context(), slug)
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     "That slug is already taken.",
		})
		return
	}
	if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcade failed in slug-check", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check slug availability."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": true})
}

func (s *Server) handlePlatformCreateArcade(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}

	var req struct {
		InviteCode  string `json:"invite_code"`
		Name        string `json:"name"`
		Slug        string `json:"slug"`
		Timezone    string `json:"timezone"`
		TitlePrefix string `json:"title_prefix"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}

	slug, err := validateNewSlug(req.Slug)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if len([]rune(name)) < 1 || len([]rune(name)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Arcade name must be between 1 and 80 characters."})
		return
	}
	tz := strings.TrimSpace(req.Timezone)
	if tz == "" {
		tz = defaultTimezone
	}
	if _, err := time.LoadLocation(tz); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid timezone %q.", tz)})
		return
	}
	titlePrefix := strings.TrimSpace(req.TitlePrefix)
	if titlePrefix == "" {
		titlePrefix = defaultTitlePrefix
	}
	if len([]rune(titlePrefix)) > 60 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Title prefix must be 60 characters or fewer."})
		return
	}

	// Pre-check slug availability before redeeming a single-use invite code.
	if _, err := s.store.GetArcade(r.Context(), slug); err == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "An arcade with that slug already exists."})
		return
	} else if !errors.Is(err, cloudstore.ErrNotFound) {
		s.cfg.Logger.Error("GetArcade failed before create arcade", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to check slug availability."})
		return
	}

	isSuper := s.isSuperAdmin(r.Context(), u.GoogleSub)
	if !isSuper {
		code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
		if code == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "An invite code is required to create an arcade."})
			return
		}
		if _, err := s.store.RedeemInviteCode(r.Context(), code, u.GoogleSub, cloudstore.InviteArcadeCreate, ""); err != nil {
			if errors.Is(err, cloudstore.ErrInviteInvalid) {
				if existing, lookupErr := s.store.GetInviteCode(r.Context(), code); lookupErr == nil {
					switch existing.Kind {
					case cloudstore.InviteSuperAdmin:
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "This is a Super-Admin invite code (SA-) — redeem it at /super-admin."})
						return
					case cloudstore.InviteArcadeCoAdmin:
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "This is an arcade co-admin code (CO-) — redeem it under 'Join as Co-Admin'."})
						return
					}
				}
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
				return
			}
			s.cfg.Logger.Error("RedeemInviteCode failed in create arcade", "slug", slug, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to verify invite code."})
			return
		}
	}

	now := time.Now().UTC()
	arcade := cloudstore.Arcade{
		Slug:        slug,
		Name:        name,
		OwnerSub:    u.GoogleSub,
		AdminSubs:   []string{},
		Timezone:    tz,
		TitlePrefix: titlePrefix,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.store.CreateArcade(r.Context(), arcade); err != nil {
		if errors.Is(err, cloudstore.ErrAlreadyExists) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "An arcade with that slug already exists."})
			return
		}
		s.cfg.Logger.Error("CreateArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create arcade."})
		return
	}
	_ = s.resolveArcadeDisplayName(r.Context(), slug, u.GoogleSub, true)
	s.cfg.Logger.Info("Created arcade", "slug", slug)
	writeJSON(w, http.StatusCreated, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) createUniqueInvite(ctx context.Context, inv cloudstore.InviteCode) (cloudstore.InviteCode, error) {
	now := time.Now().UTC()
	inv.CreatedAt = now
	if inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = now.Add(inviteTTL)
	}
	for attempt := 0; attempt < 5; attempt++ {
		code, err := generateInviteCode(inv.Kind)
		if err != nil {
			return cloudstore.InviteCode{}, err
		}
		inv.Code = code
		err = s.store.CreateInviteCode(ctx, inv)
		if err == nil {
			return inv, nil
		}
		if !errors.Is(err, cloudstore.ErrAlreadyExists) {
			return cloudstore.InviteCode{}, err
		}
	}
	return cloudstore.InviteCode{}, errors.New("could not generate unique invite code")
}

func (s *Server) handlePlatformCreateInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	var req struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	var kind cloudstore.InviteKind
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case "", string(cloudstore.InviteArcadeCreate):
		kind = cloudstore.InviteArcadeCreate
	case string(cloudstore.InviteSuperAdmin):
		kind = cloudstore.InviteSuperAdmin
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid invite kind. Expected arcade_create or super_admin."})
		return
	}
	label := strings.TrimSpace(req.Label)
	if len([]rune(label)) > 80 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite label must be 80 characters or fewer."})
		return
	}
	inv, err := s.createUniqueInvite(r.Context(), cloudstore.InviteCode{
		Kind:         kind,
		Label:        label,
		CreatedBySub: u.GoogleSub,
	})
	if err != nil {
		s.cfg.Logger.Error("CreateInviteCode failed", "kind", kind, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create invite code."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handlePlatformDeleteInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	if err := s.store.DeleteInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Invite code not found."})
			return
		}
		s.cfg.Logger.Error("DeleteInviteCode failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke invite code."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePlatformRedeemInvite(w http.ResponseWriter, r *http.Request) {
	if !s.inviteLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many invite attempts. Please wait a minute and try again."})
		return
	}
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		InviteCode   string `json:"invite_code"`
		ExpectedKind string `json:"expected_kind"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite code is required."})
		return
	}
	expectedKind := strings.ToLower(strings.TrimSpace(req.ExpectedKind))

	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed during redeem", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up invite code."})
		return
	}

	if expectedKind == string(cloudstore.InviteSuperAdmin) && inv.Kind != cloudstore.InviteSuperAdmin {
		switch inv.Kind {
		case cloudstore.InviteArcadeCreate:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade creation code (AR-) — use it at /admin under 'Create a New Arcade'."})
		case cloudstore.InviteArcadeCoAdmin:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade co-admin code (CO-) — use it at /admin under 'Join as Co-Admin'."})
		default:
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used super-admin invite code."})
		}
		return
	}

	switch inv.Kind {
	case cloudstore.InviteSuperAdmin:
		if inv.CreatedBySub == "system" {
			subs, err := s.store.ListSuperAdminSubs(r.Context())
			if err != nil {
				s.cfg.Logger.Error("ListSuperAdminSubs failed during bootstrap redeem", "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to verify platform state."})
				return
			}
			if len(subs) > 0 {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "This bootstrap code is no longer valid because a super-admin is already configured."})
				return
			}
		}
		if _, err := s.store.RedeemInviteCode(r.Context(), code, u.GoogleSub, cloudstore.InviteSuperAdmin, ""); err != nil {
			if errors.Is(err, cloudstore.ErrInviteInvalid) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
				return
			}
			s.cfg.Logger.Error("RedeemInviteCode failed during super-admin redeem", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to redeem invite code."})
			return
		}
		if err := s.store.AddSuperAdmin(r.Context(), u.GoogleSub); err != nil {
			s.cfg.Logger.Error("AddSuperAdmin failed during redeem", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to grant super-admin access."})
			return
		}
		if inv.CreatedBySub == "system" {
			if others, err := s.store.ListInviteCodes(r.Context(), cloudstore.InviteSuperAdmin, ""); err == nil {
				for _, other := range others {
					if other.Code != inv.Code && other.CreatedBySub == "system" && strings.TrimSpace(other.RedeemedBySub) == "" {
						_ = s.store.DeleteInviteCode(r.Context(), other.Code)
					}
				}
			}
		}
		s.cfg.Logger.Info("Redeemed super-admin invite", "bootstrap", inv.CreatedBySub == "system")
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":           cloudstore.InviteSuperAdmin,
			"is_super_admin": true,
		})

	case cloudstore.InviteArcadeCoAdmin:
		arcade, statusCode, errMsg := s.redeemCoAdminCode(r.Context(), code, inv, u.GoogleSub)
		if statusCode != 0 {
			writeJSON(w, statusCode, map[string]any{"error": errMsg})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":   cloudstore.InviteArcadeCoAdmin,
			"arcade": s.toArcadeSummary(arcade),
		})

	case cloudstore.InviteArcadeCreate:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "This is an arcade creation code (AR-) — use it at /admin under 'Create a New Arcade'."})

	default:
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
	}
}

func (s *Server) handlePlatformRedeemCoAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.inviteLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many invite attempts. Please wait a minute and try again."})
		return
	}
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Please sign in with Google first."})
		return
	}
	var req struct {
		InviteCode string `json:"invite_code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invite code is required."})
		return
	}

	inv, err := s.store.GetInviteCode(r.Context(), code)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid, expired, or already-used invite code."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetInviteCode failed during co-admin redeem", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to look up invite code."})
		return
	}
	arcade, statusCode, errMsg := s.redeemCoAdminCode(r.Context(), code, inv, u.GoogleSub)
	if statusCode != 0 {
		writeJSON(w, statusCode, map[string]any{"error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"arcade": s.toArcadeSummary(arcade),
	})
}

func (s *Server) redeemCoAdminCode(ctx context.Context, code string, inv cloudstore.InviteCode, userSub string) (cloudstore.Arcade, int, string) {
	if inv.Kind == cloudstore.InviteSuperAdmin {
		return cloudstore.Arcade{}, http.StatusBadRequest, "This is a Super-Admin invite code (SA-) — redeem it at /super-admin."
	}
	if inv.Kind == cloudstore.InviteArcadeCreate {
		return cloudstore.Arcade{}, http.StatusBadRequest, "This is an arcade creation code (AR-) — use it under 'Create a New Arcade'."
	}
	if inv.Kind != cloudstore.InviteArcadeCoAdmin || strings.TrimSpace(inv.ArcadeSlug) == "" {
		return cloudstore.Arcade{}, http.StatusForbidden, "This invite code is not a co-admin invite."
	}

	arcade, err := s.store.GetArcade(ctx, inv.ArcadeSlug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return cloudstore.Arcade{}, http.StatusNotFound, "Target arcade no longer exists."
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed during co-admin redeem", "arcade", inv.ArcadeSlug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to load arcade."
	}

	if _, err := s.store.RedeemInviteCode(ctx, code, userSub, cloudstore.InviteArcadeCoAdmin, arcade.Slug); err != nil {
		if errors.Is(err, cloudstore.ErrInviteInvalid) {
			return cloudstore.Arcade{}, http.StatusForbidden, "Invalid, expired, or already-used invite code."
		}
		s.cfg.Logger.Error("RedeemInviteCode failed during co-admin redeem", "arcade", arcade.Slug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to redeem invite code."
	}

	updated, err := s.store.UpdateArcade(ctx, arcade.Slug, func(a *cloudstore.Arcade) error {
		a.AdminSubs = cloudstore.NormalizeIDs(append(a.AdminSubs, userSub))
		return nil
	})
	if err != nil {
		s.cfg.Logger.Error("UpdateArcade failed during co-admin redeem", "arcade", arcade.Slug, "err", err)
		return cloudstore.Arcade{}, http.StatusInternalServerError, "Failed to add co-admin to arcade."
	}
	arcade = updated
	_ = s.resolveArcadeDisplayName(ctx, arcade.Slug, userSub, true)
	s.cfg.Logger.Info("Redeemed co-admin invite", "arcade", arcade.Slug)
	return arcade, 0, ""
}

func (s *Server) handlePlatformRemoveSuperAdmin(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	if !s.isSuperAdmin(r.Context(), u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Super-admin access required."})
		return
	}
	targetSub := strings.TrimSpace(r.PathValue("sub"))
	if err := s.store.RemoveSuperAdmin(r.Context(), targetSub); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Super-admin not found."})
			return
		}
		if errors.Is(err, cloudstore.ErrLastSuperAdmin) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Cannot remove the last super-admin."})
			return
		}
		s.cfg.Logger.Error("RemoveSuperAdmin failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to remove super-admin."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePlatformDeleteArcade(w http.ResponseWriter, r *http.Request) {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	arcade, err := s.store.GetArcade(r.Context(), slug)
	if errors.Is(err, cloudstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
		return
	}
	if err != nil {
		s.cfg.Logger.Error("GetArcade failed on delete", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to load arcade."})
		return
	}
	if !s.isArcadeOwner(r.Context(), arcade, u.GoogleSub) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Only arcade owners or super-admins can delete an arcade."})
		return
	}

	cabs, err := s.store.ListCabsByArcade(r.Context(), slug)
	if err != nil {
		s.cfg.Logger.Warn("ListCabsByArcade failed while deleting arcade", "slug", slug, "err", err)
	}
	for _, c := range cabs {
		if delErr := s.store.DeleteCab(r.Context(), c.ID); delErr != nil && !errors.Is(delErr, cloudstore.ErrNotFound) {
			s.cfg.Logger.Warn("DeleteCab failed while deleting arcade", "slug", slug, "cab_id", c.ID, "err", delErr)
			continue
		}
		s.tunnels.Disconnect(c.ID)
	}
	if err := s.store.DeleteArcade(r.Context(), slug); err != nil {
		if errors.Is(err, cloudstore.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Arcade not found."})
			return
		}
		s.cfg.Logger.Error("DeleteArcade failed", "slug", slug, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to delete arcade."})
		return
	}
	s.deleteArcadeLogs(slug)
	s.cfg.Logger.Info("Deleted arcade", "slug", slug)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
