# Navidrome Spatial Proxy

English / [简体中文](./README-CN.md)

A zero-intrusion **Sidecar Reverse Proxy** for **official upstream Navidrome**, written in pure Go standard library (zero third-party dependencies, `CGO_ENABLED=0` static binary). Without modifying Navidrome source code or maintaining a fork, it adds backend **`mpv-openJOC` real-time binaural rendering and on-demand seekable segment caching for Dolby Atmos spatial audio (AC-3 JOC / AC-4 A-JOC / AC-4 IMS)**, plus **`.m4a`-packaged MV video detection, metadata restoration, and zero-copy `raw` passthrough for all videos**.

* Companion spatial audio decoder & renderer (`mpv-openJOC`): https://github.com/sky8282/mpv-openJOC
* Full custom Navidrome fork (includes bilingual word-synced lyrics and blurred 1:1 video cover padding): https://github.com/sky8282/navidrome

---

## Highlights

| Module | Problem Solved | Key Implementation |
| :--- | :--- | :--- |
| **Zero-Intrusion Official Upgrades** | Maintaining a forked Navidrome requires ongoing upstream rebases; official `.ndp` (WASM) plugins cannot intercept media streams or spawn host binaries | Standalone sidecar proxy transparently forwarding 99% of traffic to official `deluan/navidrome` (including unbuffered `/api/events` SSE), letting you upgrade Navidrome simply by pulling the latest official image |
| **Dual-Path Spatial Audio Routing** | Official WebUI routes spatial tracks to stock FFmpeg/Opus (stripping JOC objects from AC-3 and failing completely on AC-4); mobile clients requesting `format=raw` cannot decode spatial codecs, while global transcoding degrades normal lossless FLAC/ALAC | Native spatial clients (Feishin / mpv) receive untouched `raw` bitstreams; non-native clients (WebUI / mobile) transparently receive `mpv-openJOC` 2ch/48kHz binaural fMP4 (`audio/mp4`) only for AC-3 JOC / AC-4 while regular lossless tracks remain untouched |
| **Fixed-Stride `sidx` fMP4 + In-Place Sparse Segment Cache** | Live transcoded streams lack true seeking, forcing restarts from `00:00` and discarding progress on disconnects | Fixed `2048B` header + `sidx` + `1.40x`-headroom fixed-stride segments (`49152` samples / `1.024s`, zero-extra-alloc alignment padding and `aac` peak bitrate cap); cache keys incorporate path, local `mtime`/size, source audio params, and a runtime render fingerprint (HRTF SHA-256 hash, AAC encoder, `mpv` version, and extra args); `HEAD` probes never allocate files or cancel other tracks; seeking into uncached regions launches `mpv --hr-seek=yes` with `0.256s` pre-roll discard and rewrites `moof` `mfhd`/`tfdt`; cached segments serve in microseconds, gap-fillers halt upon hitting cached boundaries, completed tracks `f.Sync()` before sealing to zero-CPU `http.ServeContent`, and eviction purges partial caches before complete LRU entries |
| **`.m4a` Video Detection, Metadata Restore & Zero-Copy Direct Play** | Renaming MV `.mp4` files to `.m4a` lets official Navidrome scan them, but APIs report `isVideo: false` / `audio/mp4`, causing audio-only playback | Pure-Go MP4 `moov`/`stsd` probing (with `ffprobe` fallback) persisted to disk; rewrites Subsonic JSON/XML and Native API responses to `video/mp4` / `isVideo: true` / `mediaType: video`, stripping conditional headers and emitting `no-cache` during async warm-up to prevent stale `304` responses; all videos (including AC-3 JOC / AC-4 tracks) pass through `raw` with zero copy (`Content-Type: video/mp4`), never rendering audio or caching huge video files to disk |
| **Zero-Mount Upstream Fetching & Metadata Cache** | Mirroring multi-library Docker volume mounts between containers is error-prone; multi-Range playback repeats upstream lookups | Forwards client auth to upstream Navidrome's `getSong` and pulls `raw` streams via internal HTTP Range by default, backed by a credential-isolated `45s` in-memory `getSong` TTL cache with `singleflight` deduplication and normalized Subsonic/Native timestamps; optional `music_dir` mount verifies file readability and falls back to HTTP automatically |
| **Process Control, Observability & Log Sanitization** | Skipping/closing players can leak transcode jobs or trigger transient `503`s; stock `mpv` misconfigurations and render bottlenecks are hard to spot; SSE stalls restarts; logs can leak tokens | Automatic `mpv`/`ffmpeg` termination on track skip, idle timeout (default `15s`), and shutdown with cancel-reason tracking; `1.5s` short slot-acquire backoff (`503` + `Retry-After: 2` when saturated) eliminates track-skip races; staged latency logs (`getSong`/`probe`/first PCM/total) and expanded `/spatial/health` telemetry; startup `mpv-openJOC` check, HRTF hashing, stale cache cleanup, credential masking, and fast `SIGTERM` shutdown |

---

## Library Ingestion Prerequisite (Important)

Official Navidrome filters library files by file extension. To allow upstream Navidrome to scan **AC-4 (A-JOC / IMS) audio** and **MV videos**, simply rename their `.mp4` extension to `.m4a`:

* **AC-3 JOC / E-AC-3 JOC**: scanned directly as `.m4a`
* **AC-4 A-JOC / AC-4 IMS**: rename `.mp4` → `.m4a`
* **MV Videos (H.264 / HEVC + AAC / AC-3 JOC / AC-4)**: rename `.mp4` → `.m4a`

Once ingested, the proxy probes each `.m4a` container automatically to restore video metadata and route spatial tracks appropriately.

---

## Supported Media & Client Routing Matrix

| Detected Media Class | Typical Codecs | Native Clients (Feishin / mpv) | Non-Native Clients (WebUI / Amcfy / DS One / DS Cloud) |
| :--- | :--- | :--- | :--- |
| **1. Standard Audio** | FLAC / ALAC / AAC / MP3 / WAV | Transparent passthrough to upstream | Transparent passthrough to upstream (lossless never forced to lossy) |
| **2. Spatial Audio** | AC-3 JOC / AC-4 A-JOC / AC-4 IMS | Forced `raw` bitstream passthrough (local rendering & 3D visualizer) | `mpv-openJOC` real-time 2ch/48kHz binaural fMP4 + in-place sparse segment cache with on-demand `--hr-seek=yes` |
| **3. Standard-Audio MV** | H.264 / HEVC + AAC | Video metadata restored; zero-copy `raw` direct play (`Content-Type: video/mp4`) | Video metadata restored; zero-copy `raw` direct play (`Content-Type: video/mp4`, zero transcoding, full `206` seeking) |
| **4. Spatial-Audio MV** | H.264 / HEVC + AC-3 JOC / AC-4 | Video metadata restored; zero-copy `raw` direct play (`Content-Type: video/mp4`) | Video metadata restored; zero-copy `raw` direct play (`Content-Type: video/mp4`, no audio rendering or disk caching, full `206` seeking) |

---

## Architecture & Workflow Diagrams

### 1. Topology & Request Routing

```mermaid
flowchart TD
    CL["Clients<br/>Feishin · WebUI · Amcfy · DS One · DS Cloud"] --> RP["Navidrome Spatial Proxy (:4534)"]

    RP --> PATH{"Path Dispatch"}
    PATH -- "/spatial/health" --> HLTH["Health & Metrics JSON<br/>mpv/ffmpeg · Cache Usage · Active Jobs"]
    PATH -- "/api/events" --> SSE["Reverse Proxy + FlushInterval=-1<br/>X-Accel-Buffering: no for SSE"]
    PATH -- "/rest/getTranscodeDecision" --> DEC["Decision Hijack<br/>Spatial Audio -> mp4/aac 2ch 48kHz<br/>All MVs / Videos -> canDirectPlay: true"]
    PATH -- "/rest/stream<br/>/rest/getTranscodeStream" --> STR["Media Stream Router<br/>stream.go"]
    PATH -- "Other /api/* · /rest/* · Static Assets" --> TRANSP["Transparent Reverse Proxy"]

    TRANSP --> MOD{"ModifyResponse<br/>Metadata endpoint?"}
    MOD -- "Yes (JSON / XML)" --> RW["rewrite.go<br/>Apply probe_cache.json video fields<br/>Trigger async WarmAsync on misses"]
    MOD -- "No" --> OUT["Return Upstream Response"]
    RW --> OUT

    SSE --> UP["Official Upstream Navidrome (:4533)"]
    TRANSP --> UP
    DEC -. "Auth-forwarded getSong" .-> UP
    STR -. "Auth-forwarded getSong / raw stream" .-> UP
```

### 2. Pure-Go MP4 Probing & Metadata Rewrite

```mermaid
flowchart TD
    IN["Encounter .m4a / .mp4 Item"] --> CHK{"Memory / probe_cache.json Hit?<br/>(Size + UpdatedAt + Duration)"}
    CHK -- "Hit" --> HIT["Return cached result in < 0.1ms"]
    CHK -- "Miss" --> CALL{"Request Type"}

    CALL -- "List / Detail API" --> WARM["Do not block response<br/>Enqueue WarmAsync (4-worker semaphore)"]
    CALL -- "Stream / Decision API" --> SYNC["In-flight deduplicated sync probe"]

    SYNC --> SRC{"Local music_dir configured & file exists?"}
    WARM --> SRC
    SRC -- "Yes" --> LOCAL["Pure-Go ProbeFile<br/>Parse moov -> mvhd / hdlr / stsd"]
    SRC -- "No" --> REMOTE["Upstream HTTP Range fetch of moov<br/>Pure-Go ProbeReader"]

    LOCAL --> OK{"Parsed OK?"}
    REMOTE --> OK
    OK -- "Failed / Non-standard" --> FFP["Fallback to ffprobe"]
    OK -- "Success" --> SAVE["Store in memory & debounced atomic write<br/>probe_cache.json"]
    FFP --> SAVE

    HIT --> APPLY{"Apply Classification"}
    APPLY -- "HasVideo == true" --> VIDRW["Subsonic: isVideo=true · video/mp4 · suffix=mp4<br/>Native: mediaType=video · suffix=mp4<br/>Backfill missing duration from mvhd"]
    APPLY -- "IsSpatial == true" --> SPRW["Mark AC-3 JOC / AC-4<br/>Backfill missing duration from mvhd"]
```

### 3. Spatial Audio Fixed-Stride `sidx` fMP4 & In-Place Sparse Segment Cache

```mermaid
flowchart TD
    REQ["Non-Native Spatial Audio Request<br/>/rest/stream or /rest/getTranscodeStream"] --> KEY["Build Isolated Cache Key<br/>ID + Path + UpdatedAt/Mtime + Size + Source Audio + Runtime Fingerprint (HRTF Hash / Encoder / mpv Ver / Args)"]
    KEY --> FULL{"All segments complete on disk?"}
    FULL -- "Yes, sealed" --> DIRECT["OpenCompleteFile<br/>Direct http.ServeContent (zero CPU)"]

    FULL -- "No, uncached or partial" --> RNG{"Parse HTTP Range"}
    RNG -- "Tail probe (total - start <= 256)<br/>and uncached" --> ZPAD["Immediate 206 zero-padded reply<br/>Prevents EOF stall in players"]
    RNG -- "Normal Range / Full" --> READ["Entry.ReadAt resolves target<br/>Header (2048B + sidx) or segIdx"]

    READ --> HITSEG{"Target segment set in bitmap?"}
    HITSEG -- "Cached" --> DISK["f.ReadAt contiguous cached segments<br/>Microsecond response + immediate Flush"]

    HITSEG -- "Uncached gap" --> PROD{"Nearby active producer?<br/>(distance <= 6 segments)"}
    PROD -- "Yes" --> WAIT["cond.Wait and reuse running mpv producer"]
    PROD -- "No" --> SPAWN["Spawn backend mpv-openJOC + ffmpeg producer"]

    SPAWN --> MODE{"Start Position"}
    MODE -- "Missing header / from 00:00" --> HEAD["Start at 00:00 -> emit 2048B header + sidx<br/>Pad each segment with free box to fixed stride"]
    MODE -- "Seek to uncached segIdx" --> SEEK["mpv --hr-seek=yes with 0.256s pre-roll<br/>skipBytesWriter drops pre-roll PCM<br/>PatchFMP4Moof rewrites mfhd & tfdt"]

    HEAD --> WRITE["WriteAt sparse .m4a + persist .meta bitmap"]
    SEEK --> WRITE
    WRITE --> STOP{"Next segment already cached?"}
    STOP -- "Yes, hit cached boundary" --> HALT["Stop producer immediately (zero duplicate work)<br/>Sync & auto-seal when complete · 15s idle grace · Partial-first LRU eviction"]
    STOP -- "No" --> WRITE
```

### 4. Zero-Copy Video Direct Play Pipeline

```mermaid
flowchart TD
    VREQ["Stream Request for Probed HasVideo == true .m4a / .mp4<br/>(Standard or AC-3 JOC / AC-4 audio, all clients)"] --> BYPASS["Bypass mpv spatial transcode & disk cache"]
    BYPASS --> MODE{"enable_video enabled?"}
    MODE -- "true (default)" --> RAWVID["serveRawMedia zero-copy passthrough<br/>Local file or upstream 206 Range passthrough<br/>Rewrite Content-Type: video/mp4<br/>Content-Disposition .m4a -> .mp4"]
    MODE -- "false" --> RAWPASS["serveRawMedia untouched raw passthrough"]
```

---

## Playback Lifecycle, Seeking & Process Management

### 1. Automatic `mpv` / `ffmpeg` Cleanup on Track Skip, Pause & Shutdown

Every background transcode process is tied to context cancellation with a `3s` `WaitDelay` and `--network-timeout=15` guard to prevent hung or zombie processes:

* **Closing the player / disconnecting on pause**: Once active HTTP readers drop to zero, an `idle_cancel_grace` timer (default `15s`, preventing unnecessary cold restarts during iOS/WebUI segmented Range buffering pauses) runs; if no new reader arrives, both `mpv` and `ffmpeg` are killed immediately, the cancel reason is recorded, and `.meta` bitmap progress is flushed to disk.
* **Skipping to another uncached spatial track**: `HEAD` probes return layout size directly without disrupting other tracks; on actual playback, `CancelOthers` immediately kills any idle producer from the previous track (0s wait) and evicts the oldest active producer for that user if `max_concurrent_per_user` is reached, while the incoming job waits up to `1.5s` for a slot before returning `503` with `Retry-After: 2`.
* **Skipping to standard audio, video, or a fully cached spatial track**: The previous spatial producer is automatically reaped within `idle_cancel_grace` (`15s`) after the player closes the old stream.
* **Live fallback mode (Windows host or explicit `timeOffset` requests)**: The pipeline is bound directly to the HTTP request context and terminates immediately on disconnect.
* **Container restart / `SIGTERM`**: Cancels the root server context concurrently with HTTP shutdown, immediately closing `/api/events` SSE streams, active responses, and `mpv` producers while flushing `probe_cache.json` and `.meta` bitmaps for sub-second restarts.

### 2. On-Demand Seek Rendering & Persistent Sparse Caching

On Linux / Docker / macOS, spatial audio uses fixed-stride `sidx` fMP4 sparse segment caching (`49152` samples ≈ `1.024s` per segment):

* **Seek anywhere, render from there (fast-forward into uncached gaps)**:
  * If the target segment is within `≤ 6` segments (~`6s`) ahead of the active `mpv` producer, the proxy waits and reuses the running producer to avoid restart overhead.
  * For larger jumps, the old producer is killed immediately and a new `mpv --hr-seek=yes --start=<target - 0.256s>` session starts; `skipBytesWriter` discards the `0.256s` pre-roll PCM to avoid decode clicks, and `PatchFMP4Moof` rewrites `mfhd` sequence numbers and `tfdt` decode timestamps.
* **Previously rendered segments stay cached (rewind / replay / restart)**: Each finished segment is written in place via `WriteAt` into the sparse `.m4a` file with `.meta` bitmap persistence. Rewinding into played sections—or replaying after a restart—reads contiguous cached segments directly from disk in microseconds without spawning `mpv`.
* **Stop immediately on cached boundaries**: If you play `02:00–03:00` first and later seek back to `01:00`, the gap-filling producer halts as soon as it reaches the already-cached `02:00` segment—zero duplicate rendering.
* **Auto-seal, durability & tiered eviction**: Once all segments in the bitmap are filled (even out of order), the `.m4a` file is synced (`f.Sync()`) before saving `.meta` and sealing to zero-CPU `http.ServeContent`. On startup, leftover `.meta.tmp` / orphan `.meta` files are cleaned up and `cache_max_size` eviction runs immediately, purging incomplete partial entries before complete LRU entries.

---

## Quick Start

### Option 1: Docker Run with Prebuilt GHCR Image (Out-of-the-Box, Recommended)

The official multi-arch image (`linux/amd64`, `linux/arm64`) automatically fetches the matching [`mpv-openJOC`](https://github.com/sky8282/mpv-openJOC) binary into `/usr/local/bin/mpv` and bundles `ffmpeg` at build time. **No manual `mpv` download, no `mpv` mount, and no pre-created `mkdir` directory are needed**—just run:

```bash
docker run -d \
  --name navidrome-spatial-proxy \
  --restart unless-stopped \
  --network host \
  -v /opt/navidrome-spatial-proxy:/data \
  ghcr.io/sky8282/navidrome-spatial-proxy:latest
```

#### 1. Where `config.yaml` Is Created

On first startup, Docker automatically creates `/opt/navidrome-spatial-proxy` on the host, and the proxy automatically writes the default `config.yaml` and creates the `cache/` folder inside it (subsequent image upgrades will never overwrite your config):

* Config file: **`/opt/navidrome-spatial-proxy/config.yaml`** (auto-generated default template)
* Cache directory: **`/opt/navidrome-spatial-proxy/cache/`** (stores probe cache and spatial audio segment cache)
* Optional HRTF directory: **`/opt/navidrome-spatial-proxy/hrtf/`** (create this folder if you want to load custom `.jochrtf` / `.sofa` models)

#### 2. Edit `config.yaml` and Restart to Apply

Open the auto-generated config file and update your settings (for example, set `upstream_url` to your official Navidrome address such as `http://192.168.1.2:4533`, or adjust `spatial_mpv_args`, bitrate, and log level):

```bash
nano /opt/navidrome-spatial-proxy/config.yaml
```

Save the file and **restart the container to apply changes** (no need to delete or recreate the container):

```bash
docker restart navidrome-spatial-proxy
```

> **Note**: Environment variables (`-e NSP_*`) take precedence over `config.yaml`. Because the command above passes no `-e` flags, every setting is controlled directly by `/opt/navidrome-spatial-proxy/config.yaml`. If you later need to change volume mounts, network mode, or add `-e` flags, stop and remove the container first (`docker stop navidrome-spatial-proxy && docker rm navidrome-spatial-proxy`), then run your updated `docker run` command (all data under `/opt/navidrome-spatial-proxy` is preserved).

#### 3. Verify Health & Logs

Check the health endpoint (confirm `"mpvAvailable": true`, `"mpvOpenJOC": true`, and that `"upstreamUrl"` matches your config), then point your clients to **`http://<YOUR-HOST>:4534`**:

```bash
curl [http://127.0.0.1:4534/spatial/health](http://127.0.0.1:4534/spatial/health)
docker logs --tail 30 navidrome-spatial-proxy
```

### Option 2: Docker Compose (With Fresh Official Navidrome / Recommended for NAS)

1. Open `docker-compose.yml` and replace `/volume1/music` under the `navidrome` service with your actual host/NAS music folder path (only Navidrome needs the music mount; the proxy streams over internal HTTP by default):

| NAS / Host Platform | Common Music Share Path |
| :--- | :--- |
| Synology / UGREEN / ZSpace | `/volume1/music` |
| fnOS (Feiniu) | `/vol1/1000/music` |
| QNAP | `/share/Music` |
| Unraid | `/mnt/user/music` |
| TrueNAS SCALE | `/mnt/<pool-name>/music` |
| Linux Server | `/mnt/music` or `/data/music` |

2. Start the stack (the image already bundles matching `mpv-openJOC` and `ffmpeg`):

```bash
docker compose up -d
```

3. Point your clients (WebUI, Feishin, Amcfy, DS One, DS Cloud, etc.) to **`http://<YOUR-HOST>:4534`** and check `/spatial/health`.

**How to Apply Changes After Deployment:**

* **Changing `docker-compose.yml` (e.g., music folder path `/volume1/music`, ports, or env vars)**: `docker compose restart` does **not** reload volume mounts. Follow the **stop → edit → recreate & start** flow:
  ```bash
  # 1. Stop and remove old containers (data in ./navidrome-data and ./proxy-data is kept)
  docker compose down

  # 2. Edit docker-compose.yml (e.g. update the music directory path)
  nano docker-compose.yml

  # 3. Recreate and start containers in the background
  docker compose up -d

  # 4. Check logs to confirm startup succeeded
  docker compose logs -f navidrome-spatial-proxy
  ```
  > After switching to a new music directory, trigger a **Full Scan** from the Navidrome WebUI menu so the new library is indexed immediately.

* **Editing only `./proxy-data/config.yaml` (`spatial_mpv_args`, bitrate, HRTF, etc.)**: No need to run `down`—just restart the proxy service:
  ```bash
  nano ./proxy-data/config.yaml
  docker compose restart navidrome-spatial-proxy
  ```

* **Upgrading to the latest images**:
  ```bash
  docker compose pull
  docker compose up -d
  ```

### Option 3: Prebuilt Static Binary / Build from Source (Lightweight Linux / macOS / Windows)

Each GitHub Release archive (`linux_amd64`, `linux_arm64`, `darwin_amd64`, `darwin_arm64`, `windows_amd64`) **comes bundled with the matching [`mpv-openJOC`](https://github.com/sky8282/mpv-openJOC) binary and `config.yaml`**. The proxy automatically prefers the bundled `mpv` next to the executable, so you only need `ffmpeg` (with `ffprobe`) installed on the host.

**Using a GitHub Release archive:**

```bash
mkdir -p /opt/navidrome-spatial-proxy
cd /opt/navidrome-spatial-proxy
tar -xzf navidrome-spatial-proxy_*_linux_amd64.tar.gz
nano config.yaml
./navidrome-spatial-proxy -config config.yaml
```

**Or build from source (requires Go 1.24+, host `ffmpeg`, and `mpv-openJOC`):**

```bash
CGO_ENABLED=0 go build -o navidrome-spatial-proxy .
./navidrome-spatial-proxy -config config.yaml
```

**Optional Linux `systemd` service (run `systemctl restart navidrome-spatial-proxy` after editing `config.yaml`):**

```bash
cat > /etc/systemd/system/navidrome-spatial-proxy.service << 'EOF'
[Unit]
Description=Navidrome Spatial Proxy
After=network.target

[Service]
Type=simple
WorkingDirectory=/opt/navidrome-spatial-proxy
ExecStart=/opt/navidrome-spatial-proxy/navidrome-spatial-proxy -config /opt/navidrome-spatial-proxy/config.yaml
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now navidrome-spatial-proxy
```

---

## Configuration Reference

Precedence order (lowest to highest): **Built-in Defaults < `config.yaml` < `NSP_*` Environment Variables < CLI Flags**. If the target `config.yaml` does not exist on startup, a default annotated template is automatically written to that path.

| `config.yaml` Key | Env Var | CLI Flag | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| — | `NSP_CONFIG` | `-config` | `config.yaml` (`/data/config.yaml` in Docker) | Path to YAML config file; auto-created with defaults on first run if missing |
| `listen_addr` | `NSP_LISTEN_ADDR` | `-listen` | `:4534` | Proxy listen address |
| `upstream_url` | `NSP_UPSTREAM_URL` | `-upstream` | `http://127.0.0.1:4533` | Official upstream Navidrome URL |
| `music_dir` | `NSP_MUSIC_DIR` | `-music-dir` | `""` | Optional local music root for direct file reads; empty uses internal HTTP Range |
| `cache_dir` | `NSP_CACHE_DIR` | `-cache-dir` | `./cache` | Root cache directory (relative paths resolve against `config.yaml`'s directory; stores `probe_cache.json` and `spatial/`) |
| `cache_max_size` | `NSP_CACHE_MAX_SIZE` | `-cache-size` | `2GB` | Max disk budget for spatial audio segment cache (partial-first, then LRU eviction) |
| `mpv_path` | `NSP_MPV_PATH` | `-mpv` | `mpv` | Path to `mpv-openJOC` binary (falls back to system `PATH` if configured path is missing) |
| `ffmpeg_path` | `NSP_FFMPEG_PATH` | `-ffmpeg` | `ffmpeg` | Path to `ffmpeg` binary (auto-selects `aac_at` > `libfdk_aac` > `aac`; falls back to `PATH` if missing) |
| `ffprobe_path` | `NSP_FFPROBE_PATH` | `-ffprobe` | `""` | Path to `ffprobe`; derived from `ffmpeg_path` or system `PATH` when empty/missing |
| `spatial_output` | `NSP_SPATIAL_OUTPUT` | `-spatial-output` | `binaural` | Spatial output mode (`binaural` / `speakers`) |
| `spatial_engine` | `NSP_SPATIAL_ENGINE` | `-spatial-engine` | `openjoc` | Spatial rendering engine (`openjoc` / `auto` / `legacy`) |
| `spatial_mode` | `NSP_SPATIAL_MODE` | `-spatial-mode` | `mid` | Spatial render mode (`mid` / `near` / `far`) |
| `spatial_hrtf` | `NSP_SPATIAL_HRTF` | `-spatial-hrtf` | `""` | Optional custom `.jochrtf` / `.sofa` file path (auto-resolves relative to `config.yaml` dir, `hrtf/`, and `mpv` dir; SHA-256 content hash is included in the cache key) |
| `spatial_dialogue_enhancement` | `NSP_SPATIAL_DIALOGUE_ENHANCEMENT` | `-spatial-dialogue` | `0` | AC-4 dialogue enhancement level (`0` disables) |
| `spatial_mpv_args` | `NSP_SPATIAL_MPV_ARGS` | `-spatial-mpv-args` | See `config.yaml` | Comma-separated extra `mpv` flags; auto-filters `--ad-joc-*` vs `--ad-ac4-*` by codec and hashes with encoder/`mpv` version/source codec into the runtime render fingerprint |
| `spatial_bitrate` | `NSP_SPATIAL_BITRATE` | `-spatial-bitrate` | `256` | Target spatial AAC bitrate in kbps (`64`–`512`) |
| `max_concurrent` | `NSP_MAX_CONCURRENT` | `-max-concurrent` | `2` | Global max concurrent transcodes (`0` = unlimited; waits up to `1.5s` when saturated before returning `503` + `Retry-After: 2`) |
| `max_concurrent_per_user` | `NSP_MAX_CONCURRENT_PER_USER` | `-max-concurrent-per-user` | `2` | Per-user max concurrent transcodes (`0` = unlimited) |
| `idle_cancel_grace` | `NSP_IDLE_CANCEL_GRACE` | `-idle-grace` | `15s` | Idle retention window before cancelling an active `mpv` producer |
| `enable_video` | `NSP_ENABLE_VIDEO` | `-enable-video` | `true` | Enable `.m4a` video probing, metadata rewrite, and `video/mp4` header override (all videos always pass through `raw` with no audio rendering or disk cache) |
| `native_clients` | `NSP_NATIVE_CLIENTS` | `-native-clients` | `feishin,mpv` | Comma-separated native spatial audio client keywords (`c` param or `User-Agent`) for `raw` passthrough |
| `log_level` | `NSP_LOG_LEVEL` | `-log-level` | `info` | Log verbosity (`debug` / `info` / `warn` / `error`) |

---

## Health & Observability

Query `GET /spatial/health` for live status and cache metrics:

```json
{
  "status": "ok",
  "uptimeSec": 3600,
  "upstreamUrl": "http://navidrome:4533",
  "mpvAvailable": true,
  "mpvOpenJOC": true,
  "mpvVersion": "mpv v0.40.0",
  "mpvPath": "/usr/local/bin/mpv",
  "ffmpegPath": "/usr/bin/ffmpeg",
  "aacEncoder": "aac",
  "hrtfHash": "9f8e7d6c5b4a3210",
  "spatialOutput": "binaural",
  "spatialEngine": "openjoc",
  "spatialMode": "mid",
  "spatialBitRate": 256,
  "profileKey": "fmp4m4a.256.binaural.openjoc.mid.0.builtin.fp.1a2b3c4d5e6f7a8b",
  "enableVideo": true,
  "probeCacheCount": 128,
  "activeTranscodes": 1,
  "runtime": {
    "numCpu": 4,
    "goroutines": 18,
    "heapAllocBytes": 6291456,
    "sysBytes": 25165824
  },
  "spatialCache": {
    "files": 12,
    "bytes": 94371840,
    "active": 1,
    "hits": 42,
    "misses": 8,
    "hitRate": 0.84,
    "avgTtfbMs": 145,
    "lastCancelReason": "idle_timeout",
    "producers": [
      {
        "key": "a1b2c3d4e5f60718",
        "user": "admin",
        "curSeg": 32,
        "doneCount": 32,
        "segCount": 210,
        "readers": 1,
        "runningSec": 9
      }
    ]
  }
}
```

---

## Project Structure

| File | Responsibility |
| :--- | :--- |
| `main.go` | Entry point, structured logging setup, module wiring, `BaseContext` binding, and fast graceful shutdown |
| `config.go` | Zero-dependency YAML parser, layered config loading (`config.yaml` / env / flags), and runtime spatial render fingerprint derivation |
| `upstream.go` | Upstream Navidrome auth forwarding (Basic vs. Bearer JWT distinction), credential-isolated `45s` `getSong` TTL cache with `singleflight` deduplication, normalized timestamps, local readability verification, internal `raw` URL builder, and HTTP Range reader |
| `probe_mp4.go` | Pure-Go bounds-safe MP4 Box (`moov`/`mvhd`/`hdlr`/`stsd`) parser with `ffprobe` fallback |
| `probe_cache.go` | In-memory + atomic JSON probe cache, in-flight deduplication, and background async warm-up |
| `fmp4.go` | `1.40x` fixed-stride `sidx` fMP4 layout math, `moov` duration patching, `moof` (`mfhd`/`tfdt`) timeline rewriting, and zero-extra-alloc `free`/`mdat` alignment padding |
| `mpv.go` | Startup `mpv-openJOC` capability/version probe and HRTF SHA-256 hashing, short-wait concurrency limiter, pooled 32KB-buffer `mpv` + `ffmpeg` spatial pipeline, `--hr-seek=yes` + `0.256s` pre-roll discard, staged timing telemetry, and credential masking |
| `spatial_cache.go` | Sparse `.m4a` + `.meta` bitmap in-place segment cache, `f.Sync()` seal durability, partial-first LRU eviction, stop-on-cached-segment scheduling, cancel-reason tracking, hit-rate/TTFB/producer metrics, and shutdown flush/termination |
| `rewrite.go` | Subsonic JSON/XML & Native API video metadata rewriting, anti-`304` warm-up cache control, and `/rest/getTranscodeDecision` hijacking |
| `stream.go` | `/rest/stream` and `/rest/getTranscodeStream` routing, zero-overhead `HEAD` fast path, enriched file + runtime cache key construction, zero-copy `raw` video passthrough, spatial `206` Range serving (`Retry-After` + staged metrics), and live fallback delivery |
| `server.go` | Transparent reverse proxy (SSE `/api/events` unbuffered flush, conditional header stripping on metadata routes), shared shutdown context, and enhanced `/spatial/health` observability endpoint |
| `config.yaml` | Default configuration template (embedded via `go:embed` and auto-written on first startup) |
| `Dockerfile` / `docker-compose.yml` | Multi-stage multi-arch Docker build (auto-bundles `mpv-openJOC` and unified `/data` volume) and Compose template |

---

## Related Projects

* Spatial audio decoding & rendering engine (`mpv-openJOC`): https://github.com/sky8282/mpv-openJOC
* Custom Navidrome fork (includes bilingual word-synced lyrics, blurred 1:1 video artwork padding, and more): https://github.com/sky8282/navidrome