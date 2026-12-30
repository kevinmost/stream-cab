package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/secrets"
)

const (
	// The release publishes a copy of the daemon under this name. Run under it,
	// the program installs itself instead of running as the daemon.
	installerName    = "install-daemon"
	defaultServerURL = "https://stream.cab"
	pairPollInterval = 3 * time.Second
)

// installerArgs reports whether to install, and with which flags. A browser may
// save a second download as "install-daemon (1).exe".
func installerArgs(exePath string, args []string) ([]string, bool) {
	if len(args) > 0 && args[0] == "install" {
		return args[1:], true
	}
	name := strings.ToLower(filepath.Base(exePath))
	return nil, len(args) == 0 && strings.HasPrefix(name, installerName)
}

// runInstallerCommand installs, and returns the exit code.
func runInstallerCommand(args []string) int {
	in := bufio.NewReader(os.Stdin)
	code := 0
	if err := runInstall(context.Background(), args, in, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "\nInstall failed: %v\n", err)
		code = 1
	}
	// A double-clicked program's window closes as soon as it exits.
	fmt.Print("\nPress Enter to close.")
	_, _ = in.ReadString('\n')
	return code
}

func runInstall(ctx context.Context, args []string, in *bufio.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	serverURL := fs.String("server-url", envOr("STREAM_CAB_SERVER_URL", "SERVER_URL"), "Stream Cab server URL")
	dir := fs.String("dir", defaultInstallDir, "Folder to install into")
	if err := fs.Parse(args); err != nil {
		return err
	}
	fmt.Fprintf(out, "Installing Stream Cab %s into %s\n\n", version, *dir)
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	// The daemon's config and data paths are relative to its folder.
	if err := os.Chdir(*dir); err != nil {
		return err
	}
	const configPath = "daemon.json"
	cfg := defaultDaemonConfig()
	if raw, err := os.ReadFile(configPath); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if v := strings.TrimSpace(*serverURL); v != "" {
		cfg.ServerURL = v
	} else {
		if cfg.ServerURL == "" {
			cfg.ServerURL = defaultServerURL
		}
		cfg.ServerURL = promptText(in, "Server (press Enter to accept)", cfg.ServerURL)
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if !strings.Contains(cfg.ServerURL, "://") {
		cfg.ServerURL = "https://" + cfg.ServerURL
	}
	allowInsecure := envOr("STREAM_CAB_ALLOW_INSECURE_HTTP") == "1" || strings.EqualFold(envOr("STREAM_CAB_ALLOW_INSECURE_HTTP"), "true")
	if err := validateServerURL(cfg.ServerURL, allowInsecure); err != nil {
		return err
	}

	// Pair first, so that whoever is at the PC can leave while the rest runs.
	paired, err := pairWithServer(ctx, cfg.ServerURL, out, pairPollInterval)
	if err != nil {
		return err
	}
	if err := saveCredentials(cfg, configPath, paired.CabToken); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nPaired with %s.\n", paired.CabName)

	if err := installService(ctx, out); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nDone. Finish setup from the cab's card on the Admin page.")
	return nil
}

type pairedCab struct {
	CabName  string `json:"cab_name"`
	CabToken string `json:"cab_token"`
}

// pairWithServer shows a code and waits until an admin enters it.
func pairWithServer(ctx context.Context, serverURL string, out io.Writer, poll time.Duration) (pairedCab, error) {
	var none pairedCab
	for {
		var started struct {
			Code   string `json:"code"`
			Secret string `json:"secret"`
		}
		status, err := postJSON(ctx, serverURL+"/daemon/v1/pair/start", struct{}{}, &started)
		if err != nil {
			return none, err
		}
		if status != http.StatusOK || started.Code == "" || started.Secret == "" {
			return none, fmt.Errorf("the server could not start pairing (HTTP %d)", status)
		}
		fmt.Fprintf(out, "\nOn the Admin page, open your cab and enter this code:\n\n        %s\n\nWaiting...\n", started.Code)

		for {
			select {
			case <-ctx.Done():
				return none, ctx.Err()
			case <-time.After(poll):
			}
			var paired pairedCab
			status, err := postJSON(ctx, serverURL+"/daemon/v1/pair/finish", map[string]string{"secret": started.Secret}, &paired)
			// The server may be restarting. Keep the code and ask again.
			if status == http.StatusGone {
				fmt.Fprintln(out, "That code expired.")
				break
			}
			if err == nil && status == http.StatusOK {
				if paired.CabToken == "" {
					return none, errors.New("server returned an invalid pairing response")
				}
				return paired, nil
			}
		}
	}
}

// postJSON decodes the reply into out only when the status is 200.
func postJSON(ctx context.Context, url string, body, out any) (int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(out)
}

// saveCredentials stores the token, and the OBS WebSocket settings if they can
// be read or set without asking or restarting OBS.
func saveCredentials(cfg daemonConfig, configPath, token string) error {
	vault := secrets.DefaultVault(filepath.Join(cfg.DataDir, "daemon-secrets.dpapi"))
	var bundle secrets.Bundle
	if secrets.NativeSupported() {
		if existing, found, err := vault.Load(); err == nil && found {
			bundle = existing
		}
	}
	bundle.CabToken = token

	if obsPath := obs.DefaultWebSocketConfigPath(); obsPath != "" {
		if wsCfg, err := obs.ReadWebSocketConfig(obsPath); err == nil {
			if wsCfg.Exists && wsCfg.ServerEnabled {
				cfg.OBSWsURL = fmt.Sprintf("ws://127.0.0.1:%d", wsCfg.ServerPort)
				if wsCfg.AuthRequired {
					bundle.OBSWsPassword = wsCfg.ServerPassword
				} else {
					bundle.OBSWsPassword = ""
				}
			} else if !obs.IsOBSRunning() && (wsCfg.Exists || obs.FindOBSExecutable() != "") {
				pw := bundle.OBSWsPassword
				if pw == "" {
					if gen, genErr := obs.GenerateWebSocketPassword(); genErr == nil {
						pw = gen
					}
				}
				port := wsCfg.ServerPort
				if port <= 0 || port > 65535 {
					port = obs.DefaultWebSocketPort
				}
				if pw != "" {
					if err := obs.WriteWebSocketConfig(obsPath, port, pw); err == nil {
						cfg.OBSWsURL = fmt.Sprintf("ws://127.0.0.1:%d", port)
						bundle.OBSWsPassword = pw
					}
				}
			}
		}
	}

	mode := os.FileMode(0o600)
	if secrets.NativeSupported() {
		if err := vault.Save(bundle); err != nil {
			return err
		}
		cfg.CabToken, cfg.OBSWsPassword = "", ""
		mode = 0o644
	} else {
		cfg.CabToken, cfg.OBSWsPassword = bundle.CabToken, bundle.OBSWsPassword
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(configPath, append(raw, '\n'), mode)
}
