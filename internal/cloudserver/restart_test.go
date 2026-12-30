package cloudserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

func postRestart(t *testing.T, cl *http.Client, baseURL, slug, cabID string) (int, cloudstore.Command, string) {
	t.Helper()
	if cl == nil {
		cl = &http.Client{}
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/arcades/"+slug+"/admin/cabs/"+cabID+"/restart", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("POST restart: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Command cloudstore.Command `json:"command"`
		Error   string             `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body.Command, body.Error
}

func sendHeartbeat(t *testing.T, baseURL, cabToken string) (int, []cloudstore.Command, int) {
	t.Helper()
	payload, _ := json.Marshal(cloudstore.CabHeartbeat{
		OBSConnected:    false,
		RecordingActive: false,
		DaemonVersion:   "v0.6.20",
		SeenAt:          time.Now().UTC(),
	})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/daemon/v1/heartbeat", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new heartbeat request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+cabToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST heartbeat: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		NextPollSec     int                  `json:"next_poll_sec"`
		PendingCommands []cloudstore.Command `json:"pending_commands"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode heartbeat response: %v", err)
	}
	return resp.StatusCode, out.PendingCommands, out.NextPollSec
}

func TestAdminRestartCabQueuesOnceReusesPendingAndDeliversViaHeartbeat(t *testing.T) {
	e := newAutoSaveTestEnv(t)

	// OBS does not need to be connected to restart the daemon.
	if err := e.store.UpdateCabHeartbeat(t.Context(), e.cab.ID, cloudstore.CabHeartbeat{
		OBSConnected:    false,
		RecordingActive: false,
		DaemonVersion:   "v0.6.20",
		SeenAt:          time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}

	code, cmd1, errMsg := postRestart(t, e.ownerCl, e.ts.URL, e.arcade.Slug, e.cab.ID)
	if code != http.StatusAccepted {
		t.Fatalf("first restart = %d (%s), want 202", code, errMsg)
	}
	if cmd1.ID == "" || cmd1.Type != "restart" || cmd1.Status != cloudstore.CommandPending {
		t.Fatalf("unexpected command: %+v", cmd1)
	}
	if cmd1.RequestedBySub != "" {
		t.Fatalf("HTTP command response leaked RequestedBySub = %q, want empty", cmd1.RequestedBySub)
	}
	storedCmd1, err := e.store.GetCommand(t.Context(), cmd1.ID)
	if err != nil {
		t.Fatalf("GetCommand: %v", err)
	}
	if storedCmd1.RequestedBySub != "sub-owner-a" {
		t.Fatalf("stored RequestedBySub = %q, want sub-owner-a", storedCmd1.RequestedBySub)
	}
	ttl := cmd1.ExpiresAt.Sub(cmd1.CreatedAt)
	if ttl < 44*time.Second || ttl > 46*time.Second {
		t.Fatalf("expiry TTL = %v, want ~45s", ttl)
	}

	// Repeating while unexpired reuses the same pending command.
	code2, cmd2, errMsg2 := postRestart(t, e.ownerCl, e.ts.URL, e.arcade.Slug, e.cab.ID)
	if code2 != http.StatusAccepted {
		t.Fatalf("repeat restart = %d (%s), want 202", code2, errMsg2)
	}
	if cmd2.ID != cmd1.ID {
		t.Fatalf("repeat restart queued new command %q, want reused %q", cmd2.ID, cmd1.ID)
	}

	// Next heartbeat carries exactly one restart command and switches to active poll cadence.
	hbCode, pending, nextPoll := sendHeartbeat(t, e.ts.URL, e.cabToken)
	if hbCode != http.StatusOK {
		t.Fatalf("heartbeat = %d, want 200", hbCode)
	}
	if len(pending) != 1 || pending[0].ID != cmd1.ID || pending[0].Type != "restart" {
		t.Fatalf("heartbeat pending_commands = %+v, want single restart %q", pending, cmd1.ID)
	}
	if pending[0].RequestedBySub != "" {
		t.Fatalf("heartbeat sent the account %q to the cab", pending[0].RequestedBySub)
	}
	if nextPoll != e.srv.cfg.ActivePollSec {
		t.Fatalf("next_poll_sec = %d, want active %d", nextPoll, e.srv.cfg.ActivePollSec)
	}

	// Reporting running clears it from pending commands; reporting done with empty detail uses restart default text.
	report := func(status cloudstore.CommandStatus) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"status": status})
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/daemon/v1/commands/"+cmd1.ID+"/result", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+e.cabToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("report %s: %v", status, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("report %s = %d, want 200", status, resp.StatusCode)
		}
	}

	report(cloudstore.CommandRunning)
	_, pendingAfterRunning, _ := sendHeartbeat(t, e.ts.URL, e.cabToken)
	if len(pendingAfterRunning) != 0 {
		t.Fatalf("pending commands after running = %+v, want empty", pendingAfterRunning)
	}

	report(cloudstore.CommandDone)
	stored, err := e.store.GetCommand(t.Context(), cmd1.ID)
	if err != nil {
		t.Fatalf("GetCommand: %v", err)
	}
	if stored.Status != cloudstore.CommandDone {
		t.Fatalf("stored status = %q, want done", stored.Status)
	}
	if !strings.Contains(strings.ToLower(stored.StatusDetail), "restart") || strings.Contains(strings.ToLower(stored.StatusDetail), "chunk") {
		t.Fatalf("restart default done detail = %q, want restart-specific message", stored.StatusDetail)
	}

	// After the prior restart finishes, a new request queues a fresh command.
	code3, cmd3, errMsg3 := postRestart(t, e.ownerCl, e.ts.URL, e.arcade.Slug, e.cab.ID)
	if code3 != http.StatusAccepted {
		t.Fatalf("new restart after done = %d (%s), want 202", code3, errMsg3)
	}
	if cmd3.ID == cmd1.ID {
		t.Fatalf("new restart reused finished command %q", cmd1.ID)
	}
}

func TestAdminRestartCabRejectsOfflineCab(t *testing.T) {
	e := newAutoSaveTestEnv(t)
	if err := e.store.UpdateCabHeartbeat(t.Context(), e.cab.ID, cloudstore.CabHeartbeat{
		OBSConnected:    true,
		RecordingActive: true,
		SeenAt:          time.Now().UTC().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("UpdateCabHeartbeat: %v", err)
	}

	code, _, errMsg := postRestart(t, e.ownerCl, e.ts.URL, e.arcade.Slug, e.cab.ID)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("offline restart = %d (%s), want 503", code, errMsg)
	}
	pending, err := e.store.ListPendingCommandsByCab(t.Context(), e.cab.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("ListPendingCommandsByCab: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("offline cab queued commands: %+v", pending)
	}
}

func TestAdminRestartCabAuthorization(t *testing.T) {
	e := newAutoSaveTestEnv(t)

	// Make Alice an approved player (not an admin).
	e.approvePlayer(t, "sub-alice", "Alice", "", false, time.Time{})

	// Create a second arcade owned by Bob (another arcade's admin).
	otherArcade := cloudstore.Arcade{
		Slug:        "other-arcade",
		Name:        "Other Arcade",
		OwnerSub:    "sub-bob",
		Timezone:    "America/New_York",
		TitlePrefix: "Other",
	}
	if err := e.store.CreateArcade(t.Context(), otherArcade); err != nil {
		t.Fatalf("CreateArcade: %v", err)
	}
	otherAdminCl, _ := loginClient(t, e.ts.URL, "bob", "return_to=/admin")

	cases := []struct {
		name     string
		cl       *http.Client
		wantCode int
	}{
		{name: "signed-out user", cl: nil, wantCode: http.StatusUnauthorized},
		{name: "approved player", cl: e.aliceCl, wantCode: http.StatusForbidden},
		{name: "other arcade admin", cl: otherAdminCl, wantCode: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errMsg := postRestart(t, tc.cl, e.ts.URL, e.arcade.Slug, e.cab.ID)
			if code != tc.wantCode {
				t.Fatalf("%s restart = %d (%s), want %d", tc.name, code, errMsg, tc.wantCode)
			}
			pending, err := e.store.ListPendingCommandsByCab(t.Context(), e.cab.ID, time.Now().UTC())
			if err != nil {
				t.Fatalf("ListPendingCommandsByCab: %v", err)
			}
			if len(pending) != 0 {
				t.Fatalf("%s queued commands: %+v", tc.name, pending)
			}
		})
	}
}
