# Public Demo

`/a/demo` and `/admin/demo` show Stream Cab without a cab. A recording plays on a loop as if it were live. The pages are the real ones; only the replies to their API calls come from code in the visitor's browser (`web/src/demo`). No daemon, OBS, detection, encoding, database or sign-in is involved. Every visitor has their own changes, kept until they close the tab or press **Reset demo**.

The demo is off, and its link is not on the homepage, until the server has footage.

## Try It Locally

```sh
mise run web:build
go run ./scripts/demo-bundle -placeholder 9m -out demo-assets.zip   # test pattern; about 30 seconds
mkdir -p /tmp/demo-assets && unzip -o demo-assets.zip -d /tmp/demo-assets
STORE_BACKEND=sqlite DEMO_ASSETS_DIR=/tmp/demo-assets go run ./cmd/server
```

Open <http://localhost:8080/a/demo>.

## Use Real Footage

You need `ffmpeg` and an 8–10 minute `.mkv` from a cab with 3 or 4 songs. Everything in it becomes public, so only use footage of players who agreed to that.

1. List the songs in `songs.json`. Times count from the start of the recording, and `end` should include the results screen. `side` is 1 or 2.

   ```json
   [
     {
       "title": "Gargoyle",
       "start": "0:42",
       "end": "2:55",
       "players": [
         { "raw_tag": "PLAYER#0001", "side": 1, "chart": "S21", "score": 946000, "result": "passed", "plate": "ROUGH" }
       ]
     }
   ]
   ```

   Or save the reply to the cab's `dvr/timeline` request from the browser's network tools, and pass it with `-timeline` instead of `-songs`. Display names and account IDs are left out.

2. Build the bundle. `-viewer-tag` is the player that visitors play as. `-detection` is optional: the `result_json` of a finished **Test Detection** run.

   ```sh
   go run ./scripts/demo-bundle -input recording.mkv -songs songs.json \
     -viewer-tag 'PLAYER#0001' -detection detection.json -out demo-assets.zip
   ```

   It prints the player tags that will be public, and the SHA-256.

3. Put the file in a GitHub release. It must not become the latest release, because cabs install updates from that one.

   ```sh
   gh release create demo-assets-1 demo-assets.zip --prerelease --latest=false --title "Demo footage"
   ```

4. Turn the demo on and deploy.

   ```sh
   fnox set HUB_DEMO_ASSETS_URL      # https://github.com/<repo>/releases/download/demo-assets-1/demo-assets.zip
   fnox set HUB_DEMO_ASSETS_SHA256
   mise run deploy
   ```

The server downloads the file once, checks it, and then shows the demo. To turn the demo off, remove both values and deploy again.

## After an API Change

The demo must answer like the real server. `go test ./internal/cloudserver` fails if a reply changed its shape. Record the new shape, then change `web/src/demo` until its tests pass:

```sh
go test ./internal/cloudserver -run TestDemo -update-demo
pnpm --dir web test
```
