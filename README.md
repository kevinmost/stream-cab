# Stream Cab

A privacy-first, multi-tenant arcade DVR and clip uploader for rhythm-game and arcade communities. Arcade PCs record continuously to local `.mkv` chunks and live 4-second HLS segments, players watch and scrub a 6-hour live DVR timeline directly from their phone over the cab's outbound tunnel, extract any range into a private MP4 clip that deletes itself after a time the arcade sets (24 hours by default), and optionally send it straight to their personal YouTube channel as an unlisted video—with **zero Google PII** collected (`openid` only; no email, name, or profile photo requested) and zero OAuth secrets on the arcade PC.

See [DESIGN.md](DESIGN.md) for architecture details and [docs/self-hosting.md](docs/self-hosting.md) to run your own instance.

- [See It In Action](#see-it-in-action)
- [How It Works](#how-it-works)
- [For Players](#for-players)
- [For Arcade Operators](#for-arcade-operators)
- [Self-Hosting Your Own Instance](#self-hosting-your-own-instance)
- [Local Development](#local-development)

## See It In Action

### 1. Watch & Scrub the 6-Hour Live DVR Timeline & Extract a Clip
Play live DVR video directly from the cabinet PC, zoom into the mirrored audio waveform and filmstrip, tighten your Start/End range, and extract a lossless private MP4 clip.

![DVR timeline scrubbing and clip extraction](docs/demos/dvr-scrub-extract.webp)

### 2. Preview, Upload to YouTube (Unlisted) & Archive
Play extracted clips in the built-in player, send them straight to your YouTube channel as unlisted videos with live upload progress, and archive finished uploads out of your active list.

![Clip playback, YouTube upload, and archiving](docs/demos/clip-upload-archive.webp)

### 3. Zero-PII Join Request & Admin Approval
Players sign in with Google (`openid` only — no email or profile info), choose a display name, and request access to the arcade. Arcade admins approve them in one click from `/admin/<slug>`.

![Zero-PII player join request and admin approval](docs/demos/join-and-approve.webp)

<sub>Demos are generated automatically against the real server and UI via <code>python3 scripts/record-demos/record.py</code>.</sub>

## How It Works

```text
Player's Phone ──HTTPS──▶ Stream Cab Server — Ubuntu VPS + Caddy + systemd (https://stream.cab/a/<slug>)
                            │  • Automatic HTTPS via Caddy + hardened systemd service
                            │  • openid + optional youtube.upload (zero Google PII)
                            │  • Firestore: opaque sub, invites, access,
                            │    timelines, clips & upload jobs (SQLite locally)
                            │  • Bounded 4 GB LRU disk cache + singleflight coalescing:
                            │    relays live HLS segments, 240×136 filmstrips & private MP4 clips
                            ▲
                            │ outbound HTTPS only (adaptive polling + always-on WebSocket tunnel; no port forwarding)
                            │
Windows OBS PC (stream-cab-daemon.exe)
   ├─ Windows DPAPI vault: cab_token + obs_ws_password (no OAuth secrets on disk)
   ├─ Continuous .mkv recording + live fMP4/HLS segmenting (~4s segments, 1–24h SSD retention)
   ├─ Optional per-cab 720p30 (~2 Mbps) low-bandwidth preview toggle (clips stay full quality)
   ├─ Compact 240×136 filmstrip & audio waveform peaks updated near the live edge
   ├─ Lossless multi-chunk ffmpeg concat (auto-splits active .mkv for live-edge clips)
   ├─ Serves HLS segments, filmstrips & clips on demand over the outbound tunnel (no R2)
   ├─ Optional direct resumable YouTube upload (cab PC → YouTube)
   └─ Lockstep GitHub Release auto-updates + safe remote admin restart
```

## Features

- **Zero Google PII:** Sign-in requests `openid` only (not `email` or `profile`). Accounts are keyed by opaque Google `sub` identifiers, and players pick a display name per arcade.
- **True live 6-hour DVR video player:** Watch playable HLS video (native on iOS/Safari, `hls.js` on desktop/Android) within ~5–10 seconds of the live edge, bidirectionally synced with a zoomable dual-lane **audio waveform** and **240×136 filmstrip** scrubber.
- **Private, self-deleting MP4 clips (no cloud object storage):** Drag Start/End handles (or tap **Set Start Here / Set End Here** or **Last 2m / 5m / 15m / 30m** presets) to extract a lossless MP4 clip stored on the cab PC and streamed privately over the tunnel with automatic expiration (24 hours by default, up to 30 days).
- **No length cap:** Extract and download clips of any length inside your cab's retention window; the UI shows an amber warning above `14:55` because unverified YouTube accounts cap uploads at 15 minutes.
- **Optional direct YouTube upload:** Connect `youtube.upload` per arcade only when you want to send a clip directly to your channel as `unlisted`. Raw video streams directly from the arcade PC to YouTube using a short-lived upload token minted per job.
- **One-time invite codes & admin approvals:** Operators create arcades and invite co-admins with single-use invite codes, and approve players by self-chosen display name.
- **Remote cabinet management:** Monitor live daemon/OBS health and profile drift, toggle **Low-bandwidth live preview (720p30)** per cab, trigger **Test DVR Split** or **Test Detection**, and safely restart the cab daemon remotely from `/admin/<slug>`. Set how long live view and clips are kept against live disk usage, turn recording on or off, and apply the recommended OBS settings in one click.
- **Minimal arcade PC footprint:** Only a revocable `cab_token` and local OBS WebSocket password live on the Windows PC, encrypted with Windows DPAPI (`CryptProtectData`).

---

## For Players

No app install or arcade PC login is required—everything runs in your phone's browser.

1. **Open your arcade's link:** Visit `https://stream.cab/a/<slug>` (or `https://stream.cab/arcade/<slug>`), shared by your arcade or club organizer, or enter the slug at `https://stream.cab`. Your browser remembers recently visited arcades locally for quick access next time.
2. **Sign in with Google:** Tap **Sign in with Google**. Stream Cab requests `openid` **only**—zero email address, display name, or profile photo is shared with Stream Cab or your arcade.
3. **Request access:** Enter a **display name** (what the arcade admin will recognize).
4. **Wait for arcade admin approval:** An arcade admin approves you once for every cab in the arcade. Songs played under your linked game tag are then saved for you automatically.
5. **Watch & scrub the live timeline** (if an admin has given you **Live view**)**:** Play live DVR video across the cab's buffer (**6 hours** by default) with audio waveform and filmstrip scrubbing right up to ~5–10 seconds behind live.
6. **Extract a private MP4 clip:** Drag the **Start** and **End** handles (or tap **Set Start Here / Set End Here** or the **Last 2m / 5m / 15m / 30m** presets) and extract your clip. There is **no length cap**—clips longer than **14:55** show an amber warning in case your YouTube account isn't verified for uploads over 15 minutes.
7. **Preview, download, or upload to YouTube:** Preview and download your private MP4 streamed directly from the cab PC (automatically deleted after the time your arcade sets, 24 hours by default). Optionally connect **`youtube.upload`** to send the clip straight from the arcade PC to your personal YouTube channel as an **unlisted** video.

**Privacy:** Your Google email, name, and profile picture are never requested or stored. YouTube upload tokens are encrypted at rest and never touch the arcade PC. Extracted MP4 clips expire automatically after the time your arcade sets (24 hours by default). See `/privacy` and `/terms` on your instance for full details.

---

## For Arcade Operators

A single arcade supports **multiple cabinets**, each with its own display name, revocable daemon token, and live health dashboard.

### 1. Create Your Arcade & Invite Co-Admins

1. Open **[`https://stream.cab/admin`](https://stream.cab/admin)** and sign in with Google (`openid` only).
2. Redeem a **one-time invite code** from the instance operator to create your arcade (name, slug, timezone, and clip title prefix).
   - Players visit `https://stream.cab/a/<slug>` (or `/arcade/<slug>`)
   - Operators manage players, cabs, and invites at `https://stream.cab/admin`
3. Optionally generate one-time **Co-Admin invite codes** inside your arcade settings to grant trusted staff admin access without collecting email addresses.

### 2. Create a Cabinet & Install the Windows Daemon (Auto-Configures OBS)

Repeat these steps for each cabinet:

1. In **`https://stream.cab/admin`**, create a cabinet.
2. Copy the one-time **Cab Daemon Token** (you can rotate it anytime under **DANGER ZONE** at the bottom of the arcade's admin page).
3. On that cabinet's Windows OBS PC, run the installer one-liner in PowerShell:

```powershell
irm https://raw.githubusercontent.com/kevinmost/stream-cab/main/scripts/install-daemon.ps1 | iex
```

The installer downloads and SHA-256-verifies `stream-cab-daemon.exe` from GitHub Releases (or pins to `$env:STREAM_CAB_VERSION` if set), installs `ffmpeg` via `winget` if missing, runs the interactive DPAPI setup wizard (sealing `cab_token` and `obs_ws_password`), and registers a silent `conhost.exe --headless` startup Scheduled Task (`StreamCab-Daemon`).

During setup, the daemon automatically:
- **Detects or enables OBS WebSocket** by reading/updating OBS's `plugin_config/obs-websocket/config.json` (generating and sealing a password if needed — no copy-pasting required).
- **Inspects and configures your active OBS profile** over WebSocket v5: sets Output Mode to `Advanced`, Recording Format to `Matroska Video (.mkv)` (avoiding Hybrid MP4's time-splitting bug), Recording Type to `Standard`, and enables **Automatic File Splitting** by time (default `5` min). If migrating from Simple mode, it preserves your existing recording folder and selects `(Use stream encoder)` for zero extra encoding overhead.

> **Existing cabs / profile switches:** Use **Apply recommended settings** under **Recording** on `/admin/<slug>`, or run `C:\stream-cab-daemon\stream-cab-daemon.exe configure-obs` on the PC, to inspect or re-apply recommended OBS DVR settings. The daemon also monitors your active OBS profile for drift and surfaces an amber **OBS Config Warning** on `/admin/<slug>` if settings change.

<details>
<summary>Manual OBS setup reference</summary>

1. Open **Tools → WebSocket Server Settings** and enable the OBS WebSocket v5 server (default `ws://127.0.0.1:4455`).
2. Open **Settings → Output**:
   - **Output Mode:** `Advanced` → **Recording** tab
   - **Recording Format:** `Matroska Video (.mkv)` (do **not** use Hybrid MP4)
   - **Video Encoder:** `(Use stream encoder)` if already streaming
   - **Automatic File Splitting:** Enable splitting by time (e.g., every 5 minutes)

</details>

**Daemon defaults:**
- **Live view retention:** `6` hours
- **DVR chunk split interval:** `5` minutes
- **Keep recording:** `ON` (starts OBS recording again whenever it stops)
- **Auto-updates:** Locked to match the Stream Cab server's exact GitHub release tag

4. Back in **`https://stream.cab/admin`**, confirm the cabinet reports healthy daemon connectivity, active OBS recording, and split support.

### 3. Set Storage & Recording Remotely

Open a cab on `/admin/<slug>` while it is online:

- **Storage:** live view retention (1–24 hours), saved clip retention (1–30 days, for new clips), and max clips per player on that cab (10–500, default 50). The page shows free space and what your choices would take up, and refuses ones that do not fit.
- **Recording:** keep recording on or off, the split length, and the recommended OBS settings.

Values saved here replace the ones in the cab's `daemon.json`.

At the clip limit, a new clip replaces the player's oldest automatic clip. Clips saved by hand are never replaced. To keep 10 GB free, a cab shortens live view (to 1 hour at least) and then pauses automatic clips; it never deletes saved clips early for space. Players and admins see a banner while that lasts.

### 4. Approve Players by Display Name

When players request access from `https://stream.cab/a/<slug>`, they appear at the top of **Players** on `/admin/<slug>` under their chosen **display name** (no email addresses are ever collected). Approving or blocking a player covers every cab in the arcade.

Each approved player has two switches that only admins can change:
- **Auto-save** (on for new players): songs played under their linked game tag are saved as clips. Turning it off keeps existing clips until they expire.
- **Live view** (off for new players): they can watch the live timeline and cut their own clips from it.

Promote trusted organizers to **Arcade Admin** to give them full access.

### Logs & Troubleshooting

- **Server (Ubuntu VPS — `systemd` + Caddy):** Structured JSON logs are captured by `journald`, and `https://<your-domain>/healthz` reports the live version and OAuth status. Set `LOG_LEVEL=debug` for verbose output.
  ```bash
  mise run vps:logs                                 # last 100 stream-cab log lines over SSH
  # Or directly on the VPS:
  systemctl status stream-cab caddy --no-pager
  journalctl -u stream-cab -n 100 --no-pager
  journalctl -u caddy -n 100 --no-pager
  ```
- **Windows Cab Daemon:** Rotating structured logs are written to `C:\stream-cab-daemon\data-daemon\daemon.log` (backups `daemon.log.1`–`daemon.log.3`). Tail live logs in PowerShell:
  ```powershell
  Get-Content "C:\stream-cab-daemon\data-daemon\daemon.log" -Tail 50 -Wait
  ```
  You can also restart an online cab daemon remotely using **Restart Daemon** on `/admin/<slug>` (refuses safely if clips, uploads, or commands are active).

---

## Self-Hosting Your Own Instance

Stream Cab runs on an **Ubuntu VPS (`systemd` + Caddy with automatic ACME HTTPS) + Google Cloud Firestore**. **`mise` is the only local tool prerequisite**—it manages pinned `go`, `node`, `pnpm`, `fnox`, `age`, `jq`, `python`, and hermetic `gcloud` (under `.gcloud/`), while deployment settings and secrets stay `age`-encrypted in [`fnox.toml`](fnox.toml):

```bash
mise install
mise run secrets:keygen                    # save ~/.config/fnox/stream-cab-age.txt in your password manager
fnox set HUB_GCP_PROJECT_ID
fnox set HUB_BASE_URL                      # e.g. https://example.com
fnox set HUB_CONTACT_EMAIL                 # public contact email for /privacy and /terms
fnox set HUB_VPS_HOST                      # VPS hostname or IP (root SSH key login)
fnox set HUB_VPS_TLS_MODE                  # acme (after DNS points to VPS), file, or internal
mise run gcloud:auth
mise run fnox:store-gcloud-api-credentials # Google OAuth client (openid + youtube.upload ONLY)
mise run deploy                            # builds web UI + static linux/amd64 binary, installs via systemd + Caddy (`mise run vps:deploy` alias)

# First-time super-admin bootstrap (zero PII):
# Run `mise run vps:bootstrap-code` (or on the VPS: `journalctl -u stream-cab | grep bootstrap_invite_code`)
# to get the one-time SA-XXXX-XXXX code, visit <BASE_URL>/super-admin, sign in with Google, and claim Super-Admin access.
# From /super-admin you can create/manage arcades, mint AR-XXXX-XXXX arcade creation codes,
# and mint SA-XXXX-XXXX super-admin invite codes. Arcade owners mint CO-XXXX-XXXX co-admin codes
# inside their arcade's Admin Console (redeemed at <BASE_URL>/admin).
```

To offer a public demo that needs no cab, see **[docs/demo.md](docs/demo.md)**.

See **[docs/self-hosting.md](docs/self-hosting.md)** for the full VPS setup (Firestore + `stream-cab-vps` service account, Secret Manager encryption key, TLS modes, DNS cutover, rollback, and key rotation), Google OAuth verification checklist, and environment variable reference.

---

## Local Development

The web UI lives in `web/` (React 19, TypeScript, Vite, Tailwind CSS v4, managed with `pnpm`) and compiles into `internal/webui/dist/` (embedded by `cmd/server` via `internal/webui`).

Install dependencies once after cloning:

```bash
mise install
mise run web:install
```

Run the server locally (SQLite + local LRU disk cache, reading optional OAuth settings from `fnox`):

```bash
mise run dev
```

Or run the bare server without `fnox`:

```bash
export GOOGLE_CLIENT_ID="..."
export GOOGLE_CLIENT_SECRET="..."
mise run server:dev
```

Run the Vite HMR dev server alongside the backend:

```bash
mise run web:dev
```

Verify checks, tests, and static builds:

```bash
mise run lint
mise run test
mise run build
```
