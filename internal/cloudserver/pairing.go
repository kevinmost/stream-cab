package cloudserver

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

// A PC pairs by showing a code that an admin types on the dashboard. The PC
// keeps a secret, and trades it for a cab token once the code is entered.
//
// Pending pairings live in memory: there is one server, and after a restart the
// installer only has to show a new code.

const (
	pairCodeTTL = 15 * time.Minute
	// Anyone can start a pairing, so their number is limited.
	maxPendingPairings = 500
)

type pendingPairing struct {
	code    string
	expires time.Time
	// Empty until an admin enters the code.
	arcadeSlug string
	cabID      string
}

type pairings struct {
	mu       sync.Mutex
	bySecret map[string]pendingPairing // by hash of the PC's secret
}

// dropExpired must be called with mu held.
func (p *pairings) dropExpired(now time.Time) {
	for key, pending := range p.bySecret {
		if now.After(pending.expires) {
			delete(p.bySecret, key)
		}
	}
}

// normalizePairingCode lets an admin type a code in any case, with or without the hyphen.
func normalizePairingCode(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
}

func newPairingCode() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	for i := range buf {
		buf[i] = inviteCodeAlphabet[int(buf[i])%len(inviteCodeAlphabet)]
	}
	return string(buf[:4]) + "-" + string(buf[4:]), nil
}

func (s *Server) handleDaemonPairStart(w http.ResponseWriter, r *http.Request) {
	if !s.pairLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many pairing attempts. Please wait a minute and try again."})
		return
	}
	code, err := newPairingCode()
	var secret string
	if err == nil {
		secret, err = crypto.RandomToken(32)
	}
	if err != nil {
		s.cfg.Logger.Error("Failed to start pairing", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to create a pairing code."})
		return
	}
	now := time.Now().UTC()
	s.pairings.mu.Lock()
	defer s.pairings.mu.Unlock()
	s.pairings.dropExpired(now)
	if len(s.pairings.bySecret) >= maxPendingPairings {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Too many PCs are pairing. Try again in a few minutes."})
		return
	}
	if s.pairings.bySecret == nil {
		s.pairings.bySecret = make(map[string]pendingPairing)
	}
	s.pairings.bySecret[crypto.HashToken(secret)] = pendingPairing{code: code, expires: now.Add(pairCodeTTL)}
	writeJSON(w, http.StatusOK, map[string]any{"code": code, "secret": secret})
}

// handleDaemonPairFinish answers 202 until an admin enters the code, and 410
// once the PC has to start over.
func (s *Server) handleDaemonPairFinish(w http.ResponseWriter, r *http.Request) {
	if !s.pairPollLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests."})
		return
	}
	var req struct {
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	expired := func() {
		writeJSON(w, http.StatusGone, map[string]any{"error": "This pairing code has expired."})
	}
	key := crypto.HashToken(req.Secret)

	// Held until the token is saved, so that one code gives out one token.
	s.pairings.mu.Lock()
	defer s.pairings.mu.Unlock()
	s.pairings.dropExpired(time.Now().UTC())
	pending, ok := s.pairings.bySecret[key]
	if !ok {
		expired()
		return
	}
	if pending.cabID == "" {
		writeJSON(w, http.StatusAccepted, map[string]any{"pending": true})
		return
	}
	cab, err := s.store.GetCab(r.Context(), pending.cabID)
	if errors.Is(err, cloudstore.ErrNotFound) || (err == nil && !strings.EqualFold(cab.ArcadeSlug, pending.arcadeSlug)) {
		delete(s.pairings.bySecret, key)
		expired()
		return
	}
	var rawToken string
	if err == nil {
		rawToken, err = crypto.RandomToken(32)
	}
	if err == nil {
		err = s.store.SetCabTokenHash(r.Context(), cab.ID, crypto.HashToken(rawToken))
	}
	if err != nil {
		s.cfg.Logger.Error("Failed to pair cab daemon", "cab_id", pending.cabID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save cab token."})
		return
	}
	delete(s.pairings.bySecret, key)
	s.tunnels.Disconnect(cab.ID)
	s.cfg.Logger.Info("Paired cab daemon", "arcade", cab.ArcadeSlug, "cab_id", cab.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"cab_id":      cab.ID,
		"cab_name":    cab.Name,
		"arcade_slug": cab.ArcadeSlug,
		"cab_token":   rawToken,
	})
}

// handleAdminPairCab gives the cab to the PC that shows the code. The cab's
// current PC keeps working until the new one collects its token.
func (s *Server) handleAdminPairCab(w http.ResponseWriter, r *http.Request) {
	arcade, cab, ok := s.authorizeCabAdmin(w, r)
	if !ok {
		return
	}
	if !s.inviteLimiter.allow(requestClientIP(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many attempts. Please wait a minute and try again."})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
		return
	}
	code := normalizePairingCode(req.Code)

	s.pairings.mu.Lock()
	defer s.pairings.mu.Unlock()
	s.pairings.dropExpired(time.Now().UTC())
	for key, pending := range s.pairings.bySecret {
		if pending.cabID == "" && normalizePairingCode(pending.code) == code {
			pending.arcadeSlug, pending.cabID = arcade.Slug, cab.ID
			s.pairings.bySecret[key] = pending
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": "That code does not match any PC. Check the code on the PC's screen."})
}

// handleDaemonInstaller sends a browser to the installer of this server's
// release, so that the address on a cab PC is short and never changes.
func (s *Server) handleDaemonInstaller(w http.ResponseWriter, r *http.Request) {
	path := "latest/download"
	if tag := s.desiredDaemonVersion(); tag != "" {
		path = "download/" + tag
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "https://github.com/"+s.cfg.ReleaseRepo+"/releases/"+path+"/install-daemon.exe", http.StatusFound)
}
