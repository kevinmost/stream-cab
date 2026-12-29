package obs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestEnsureWebSocketConfigStates(t *testing.T) {
	t.Run("not_installed", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
		c := NewClient("", "", nil)
		c.SetConfigPath(cfgPath)
		c.SetProcessHooks(func() bool { return false }, func() string { return "" })

		_, _, state, _, running, synced := c.EnsureWebSocketConfig(true)
		if state != StateNotInstalled || running || synced {
			t.Fatalf("got state=%q running=%v synced=%v, want %q false false", state, running, synced, StateNotInstalled)
		}
	})

	t.Run("not_running_autowrites_config", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
		var gotURL, gotPass string
		c := NewClient("", "", nil)
		c.SetConfigPath(cfgPath)
		c.SetProcessHooks(func() bool { return false }, func() string { return "/fake/obs" })
		c.SetOnCredentialsSynced(func(u, p string) { gotURL, gotPass = u, p })

		wsURL, pw, state, _, running, synced := c.EnsureWebSocketConfig(true)
		if state != StateNotRunning || running || !synced {
			t.Fatalf("got state=%q running=%v synced=%v", state, running, synced)
		}
		if wsURL != "ws://127.0.0.1:4455" || pw == "" || gotURL != wsURL || gotPass != pw {
			t.Fatalf("unexpected synced creds: wsURL=%q gotURL=%q pwLen=%d", wsURL, gotURL, len(pw))
		}
		wsCfg, err := ReadWebSocketConfig(cfgPath)
		if err != nil || !wsCfg.Exists || !wsCfg.ServerEnabled || !wsCfg.AuthRequired || wsCfg.ServerPassword != pw || wsCfg.FirstLoad {
			t.Fatalf("unexpected written config: %+v err=%v", wsCfg, err)
		}
	})

	t.Run("websocket_disabled_while_running_does_not_overwrite", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
		orig := `{"server_enabled":false,"server_port":4455,"auth_required":true,"server_password":"keep"}`
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}
		c := NewClient("", "", nil)
		c.SetConfigPath(cfgPath)
		c.SetProcessHooks(func() bool { return true }, func() string { return "/fake/obs" })

		_, _, state, _, running, synced := c.EnsureWebSocketConfig(true)
		if state != StateWebSocketDisabled || !running || synced {
			t.Fatalf("got state=%q running=%v synced=%v, want %q true false", state, running, synced, StateWebSocketDisabled)
		}
		raw, err := os.ReadFile(cfgPath)
		if err != nil || string(raw) != orig {
			t.Fatalf("config.json was modified while OBS was running: %q err=%v", string(raw), err)
		}
	})
}

func startFakeOBSAuthServer(t *testing.T, expectedPassword string, mode *atomic.Value) (port int, closeFn func()) {
	t.Helper()
	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		const salt = "test-salt"
		const challenge = "test-challenge"
		_ = ws.WriteJSON(map[string]any{
			"op": opHello,
			"d": map[string]any{
				"obsWebSocketVersion": "5.4.0",
				"rpcVersion":          1,
				"authentication": map[string]any{
					"challenge": challenge,
					"salt":      salt,
				},
			},
		})
		var env wsEnvelope
		if err := ws.ReadJSON(&env); err != nil || env.Op != opIdentify {
			return
		}
		var ident identifyData
		if err := json.Unmarshal(env.D, &ident); err != nil {
			return
		}
		if ident.Authentication != computeOBSAuth(expectedPassword, salt, challenge) {
			_ = ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(4009, "Authentication failed"))
			return
		}
		_ = ws.WriteJSON(map[string]any{"op": opIdentified, "d": map[string]any{"negotiatedRpcVersion": 1}})
		for {
			var req wsEnvelope
			if err := ws.ReadJSON(&req); err != nil {
				return
			}
			if req.Op != opRequest {
				continue
			}
			var rdata requestData
			if err := json.Unmarshal(req.D, &rdata); err != nil {
				continue
			}
			respData := map[string]any{}
			switch rdata.RequestType {
			case "GetRecordStatus":
				respData = map[string]any{"outputActive": false, "outputPaused": false, "outputPath": ""}
			case "GetStreamStatus":
				respData = map[string]any{"outputActive": false}
			case "GetProfileList":
				respData = map[string]any{"currentProfileName": "Default", "profiles": []string{"Default"}}
			case "GetProfileParameter":
				cat, _ := rdata.RequestData["parameterCategory"].(string)
				name, _ := rdata.RequestData["parameterName"].(string)
				val := ""
				switch cat + "/" + name {
				case "Output/Mode":
					val, _ = mode.Load().(string)
				case "AdvOut/RecType":
					val = "Standard"
				case "AdvOut/RecFormat2":
					val = "mkv"
				case "AdvOut/RecSplitFile":
					val = "true"
				case "AdvOut/RecSplitFileType":
					val = "Time"
				case "AdvOut/RecSplitFileTime":
					val = "5"
				}
				respData = map[string]any{"parameterValue": val, "defaultParameterValue": val}
			case "SetProfileParameter":
				cat, _ := rdata.RequestData["parameterCategory"].(string)
				name, _ := rdata.RequestData["parameterName"].(string)
				if cat == "Output" && name == "Mode" {
					if v, ok := rdata.RequestData["parameterValue"].(string); ok {
						mode.Store(v)
					}
				}
			}
			_ = ws.WriteJSON(map[string]any{
				"op": opRequestResponse,
				"d": map[string]any{
					"requestType":   rdata.RequestType,
					"requestId":     rdata.RequestID,
					"requestStatus": map[string]any{"result": true, "code": 100},
					"responseData":  respData,
				},
			})
		}
	}))
	u, _ := url.Parse(srv.URL)
	_, pStr, _ := strings.Cut(u.Host, ":")
	port, _ = strconv.Atoi(pStr)
	return port, srv.Close
}

func TestSelfHealSyncsPasswordAndReportsAuthFailureAndRestartRequired(t *testing.T) {
	var mode atomic.Value
	mode.Store("Simple")
	port, closeSrv := startFakeOBSAuthServer(t, "real-pass", &mode)
	defer closeSrv()

	cfgPath := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
	if err := WriteWebSocketConfig(cfgPath, port, "real-pass"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var syncedPass string
	c := NewClient("ws://127.0.0.1:"+strconv.Itoa(port), "stale-pass", nil)
	c.SetConfigPath(cfgPath)
	c.SetProcessHooks(func() bool { return true }, func() string { return "/fake/obs" })
	c.SetOnCredentialsSynced(func(_, pw string) {
		mu.Lock()
		syncedPass = pw
		mu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for !c.Status().Connected && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !c.Status().Connected || c.Status().State != StateConnected {
		t.Fatalf("expected silent sync to connect, got status=%+v", c.Status())
	}
	mu.Lock()
	gotSync := syncedPass
	mu.Unlock()
	if gotSync != "real-pass" {
		t.Fatalf("syncedPass = %q, want real-pass", gotSync)
	}

	res, err := c.ConfigureDVRProfile(ctx, ConfigureDVROptions{ChunkMinutes: 5})
	if err != nil {
		t.Fatalf("ConfigureDVRProfile: %v", err)
	}
	if !res.RequiresOBSRestart || !c.Status().RestartRequired {
		t.Fatalf("expected RequiresOBSRestart=true and Status.RestartRequired=true, got res=%+v status=%+v", res, c.Status())
	}
	// Deferred refreshProfileConfig on the same connection must not clear RestartRequired.
	time.Sleep(150 * time.Millisecond)
	if !c.Status().RestartRequired {
		t.Fatalf("RestartRequired cleared prematurely on same connection")
	}

	// Reconnect clears RestartRequired.
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	c.WakeReconnect()
	deadline = time.Now().Add(5 * time.Second)
	for (!c.Status().Connected || c.Status().RestartRequired) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !c.Status().Connected || c.Status().RestartRequired {
		t.Fatalf("expected reconnect to clear RestartRequired, got status=%+v", c.Status())
	}
	cancel()

	// Auth failure when config.json also has the wrong password.
	badCfgPath := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
	if err := WriteWebSocketConfig(badCfgPath, port, "wrong-pass"); err != nil {
		t.Fatal(err)
	}
	c2 := NewClient("ws://127.0.0.1:"+strconv.Itoa(port), "wrong-pass", nil)
	c2.SetConfigPath(badCfgPath)
	c2.SetProcessHooks(func() bool { return true }, func() string { return "/fake/obs" })
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go c2.Run(ctx2)
	deadline = time.Now().Add(5 * time.Second)
	for c2.Status().State != StateAuthFailed && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if c2.Status().State != StateAuthFailed {
		t.Fatalf("expected state=%q, got %+v", StateAuthFailed, c2.Status())
	}
}

func TestResetWebSocketConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
	if err := WriteWebSocketConfig(cfgPath, 4466, "old-pass"); err != nil {
		t.Fatal(err)
	}

	running := true
	var gotURL, gotPass string
	c := NewClient("ws://127.0.0.1:4466", "old-pass", nil)
	c.SetConfigPath(cfgPath)
	c.SetProcessHooks(func() bool { return running }, func() string { return "/fake/obs" })
	c.SetOnCredentialsSynced(func(u, p string) { gotURL, gotPass = u, p })

	if err := c.ResetWebSocketConfig(); err == nil {
		t.Fatal("expected ResetWebSocketConfig to refuse while OBS is running")
	}

	running = false
	if err := c.ResetWebSocketConfig(); err != nil {
		t.Fatalf("ResetWebSocketConfig: %v", err)
	}
	wsCfg, err := ReadWebSocketConfig(cfgPath)
	if err != nil {
		t.Fatalf("ReadWebSocketConfig: %v", err)
	}
	if wsCfg.ServerPort != 4466 || !wsCfg.ServerEnabled || !wsCfg.AuthRequired || wsCfg.ServerPassword == "" || wsCfg.ServerPassword == "old-pass" {
		t.Fatalf("unexpected reset config: %+v", wsCfg)
	}
	if gotURL != "ws://127.0.0.1:4466" || gotPass != wsCfg.ServerPassword {
		t.Fatalf("synced creds = (%q, %q), want (ws://127.0.0.1:4466, %q)", gotURL, gotPass, wsCfg.ServerPassword)
	}
}
