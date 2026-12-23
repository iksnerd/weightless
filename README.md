# Weightless

A hybrid BitTorrent v1+v2 (BEP 3/7/48/52) tracker and data registry built in Go. Zero-CGO, single binary, SQLite-backed.

Weightless is a protocol for distributing datasets, model weights, and large files over BitTorrent — with built-in metadata registration, verification, and branding.

## Quick Start

```bash
# Build weightless + CLI
go build -o weightless ./cmd/tracker/
go build -o wl ./cmd/wl/

# Run the tracker
# The tracker will not start without REGISTRY_KEY, the key for its write API.
export REGISTRY_KEY=$(openssl rand -hex 32)
./weightless
# → Weightless Tracker live on :8080

# Create a branded torrent and register it
./wl create --name "My Dataset" --tracker http://localhost:8080 --api-key "$REGISTRY_KEY" ./path/to/data

# Open the .torrent in Transmission / qBittorrent and start seeding
```

## What it does

- **Registry API** — torrents are registered with metadata (name, publisher, license, category, tags). The tracker only serves peers for registered hashes.
- **Hybrid v1+v2** — creates BEP 52 hybrid torrents and accepts both SHA-1 (20-byte) and SHA-256 (32-byte) info hashes on announce/scrape. v1 and v2 clients share the same registry.
- **In-memory swarm state** — peer data lives in RAM for fast announce responses, with periodic background flush to SQLite.
- **Single binary** — Go + SQLite (WAL mode, zero-CGO). No external databases, no message queues.
- **Scale-to-zero** — runs on Cloud Run or similar. Litestream replicates SQLite to GCS/S3 for durability.
- **Registry-only tracking** — rejects unregistered hashes. No open tracker abuse.

---

## Architecture

```
┌─────────────┐     ┌──────────────┐     ┌─────────────────┐
│  wl CLI     │────▶│  Tracker     │◀────│  BT Clients     │
│  (create)   │     │  (Go binary) │     │  (Transmission)  │
└─────────────┘     └──────┬───────┘     └─────────────────┘
                           │
                    ┌──────▼───────┐
                    │  In-Memory   │ (High Performance,
                    │  Swarm State │  Registry-Only)
                    └──────┬───────┘
                           │ (Periodic Background Flush)
                    ┌──────▼───────┐
                    │  SQLite      │
                    │  (WAL mode)  │
                    └──────────────┘
```

**Key Features of the Tracker:**
- **High-Performance In-Memory State:** Active swarms are tracked in RAM for zero-latency `/announce` responses, with periodic background flushes to SQLite for durability.
- **Registry-Only Tracking:** The tracker is "closed" and will immediately reject any `/announce` requests for `info_hash`es that haven't been explicitly registered via the API. This prevents database bloat and abuse.
- **IP Rate Limiting:** Built-in Token Bucket rate limiter (5 req/sec) protects against DDoS and aggressive scraping.
- **Authenticated Swarms:** Signed passkeys (HMAC-SHA256) for user-level bandwidth tracking without a central user database.
- **Downtime Resilience:** Three-tier usage tracking (RAM -> SQLite backlog -> external sync) handles network outages gracefully.
- **Observability:** Exposes a `/metrics` endpoint in Prometheus format.
- **LangSec-hardened parsers:** Typed announce recognizer, bounded bencode validator, strict BEP 3 handshake, and torrent file paths validated before anything touches disk. Every untrusted input boundary recognizes against a formal grammar before any business logic runs — no shotgun parsers in the public attack surface.

**Tracker endpoints:**

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/` | GET | Version string |
| `/announce` | GET | BEP 3/7/52 peer announce (compact format, rate-limited, registry-only) |
| `/scrape` | GET | BEP 48 swarm stats (rate-limited, max 100 hashes per request) |
| `/api/registry` | GET | Lookup torrent metadata by info_hash (v2 or v1 hash) |
| `/api/registry` | POST | Register torrent metadata (JSON body) |
| `/api/registry` | DELETE | Takedown: remove entry + block hash (requires API key) |
| `/api/registry/search` | GET | Search registry by name, category, publisher, tags |
| `/api/registry/torrent` | GET | Download .torrent file by info_hash |
| `/api/registry/meta` | GET | Pre-parsed JSON metadata (file tree, piece info, total size) |
| `/api/hub/publishers` | POST | Create a publisher (requires `REGISTRY_KEY`) |
| `/api/hub/repos/{publisher}/{name}` | GET | Repository head and paginated history |
| `/api/hub/repos/{publisher}/{name}/revisions` | POST | Publish a signed revision |
| `/api/hub/repos/{publisher}/{name}/revisions/{id}` | GET | One revision |
| `/metrics` | GET | Prometheus metrics (swarms, peers, request counts) |
| `/health` | GET | DB health check |

See [docs/API_SPEC.md](docs/API_SPEC.md) for full request/response documentation and Next.js integration examples.

## `wl` CLI

The `wl` CLI creates, downloads and seeds torrents. `wl create` registers data with the tracker; `wl get` downloads it from the P2P swarm; `wl seed` serves data you already have; `wl keygen`, `wl publish`, `wl mirror` and `wl pull` work with [hub repositories](#hub-repositories); `wl version` prints the build version.

### Install

**From source (requires Go 1.26.12+):**
```bash
CGO_ENABLED=0 go build -o wl ./cmd/wl/
sudo mv wl /usr/local/bin/   # optional: make it available system-wide
```

`CGO_ENABLED=0` matters: with cgo on (the default for native builds), the BitTorrent library links its C++ uTP and C SQLite code.

**Cross-compile for distribution:**
```bash
# macOS ARM
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o wl-darwin-arm64 ./cmd/wl/

# macOS Intel
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o wl-darwin-amd64 ./cmd/wl/

# Linux
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o wl-linux-amd64 ./cmd/wl/

# Windows
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o wl-windows-amd64.exe ./cmd/wl/
```

### `wl create` — Register data

```
wl create [flags] <path>

Flags:
  --name          Display name (default: basename of path)
  --tracker       Tracker base URL (default: http://localhost:8080)
  --piece-length  Piece size in bytes, power of 2 (default: chosen from the
                  content size, 256 KiB to 16 MiB)
  --api-key       API key for authenticated registration
  --private       Disable DHT/PEX (make tracker the sole authority)
  --description   Description of the dataset/model
  --publisher     Publisher or organization
  --license       License (e.g. MIT, CC-BY-4.0)
  --category      Category (e.g. models, datasets)
  --tags          Comma-separated tags
  --comment       Optional comment stored in the torrent file
  --stream        Torrentify a remote http(s) URL without downloading it
                  (carried as a BEP 19 web seed); mutually exclusive with <path>
  --webseed       BEP 19 web seed URL, repeatable
```

See [docs/CLI_SPEC.md](docs/CLI_SPEC.md) for the full flag reference, `--stream` mode, and `wl version`.

```bash
# Single file
wl create --name "Llama-3-8B.safetensors" ./llama-3-8b.safetensors

# Directory with full metadata
wl create --name "ImageNet-2026" \
  --description "ImageNet validation set" \
  --publisher "Stanford" \
  --license "Custom" \
  --category "datasets" \
  ./imagenet/

```

Creates a hybrid v1+v2 `.torrent`, registers it with the tracker, and outputs a magnet link. The `.torrent` file works with any modern client (Transmission 4.x, qBittorrent, Deluge, etc).

The `.torrent` never carries your passkey, because it is uploaded and shared. `wl seed` and `wl get` add it when they announce. On a tracker that requires passkeys, a third-party client needs your passkey announce URL (`<tracker>/announce/<user>.<signature>`) added by hand.

### `wl get` — Download from the swarm

```
wl get [flags] <magnet-link>

Flags:
  --tracker       Tracker base URL (default: http://localhost:8080)
  --output        Output directory (default: current directory)
                  A file already there is never overwritten, unless an earlier download of this torrent wrote it.
  --user-id       User ID for passkey auth (or set WL_USER_ID env)
  --secret        Tracker secret for passkey signing (or set TRACKER_SECRET env)
  --seed          Keep seeding after the download until interrupted
```

```bash
# Download using a magnet link
wl get "magnet:?xt=urn:btih:abc123...&dn=My-Dataset&tr=http://tracker:8080/announce"

# With passkey auth
wl get --tracker https://tracker.example --user-id alice "magnet:?xt=urn:btih:abc123..."
```

Your passkey is sent only to the tracker set by `--tracker` or `WL_TRACKER`. A magnet that names another tracker is still followed, without it.

Resolves the magnet link, fetches metadata from the tracker (or from peers), then downloads from the swarm and any web seeds, verifying every piece. Running it again resumes a partial download.

### `wl seed` — Serve data you already have

```
wl seed [flags] <torrent-file> <data-path>
```

`<data-path>` is the file of a single-file torrent, or the directory holding the files of a multi-file one. The data is verified first and never modified.

```bash
wl seed model.safetensors.torrent ./model.safetensors
```

## Hub repositories

A repository (`publisher/name`, type `model` or `dataset`) is a chain of signed, immutable revisions, each pointing at a registered torrent.

```bash
# Once per publisher: create a key, then have the operator register the public key.
wl keygen
curl -X POST http://localhost:8080/api/hub/publishers \
  -H "X-Weightless-Key: $REGISTRY_KEY" \
  -d '{"name":"acme","public_key":"<hex printed by wl keygen>"}'

# Publish (creates the torrent, signs the revision; no REGISTRY_KEY needed).
wl publish --type model --message "first release" ./weights acme/tiny-model

# Download the latest revision, or a specific one.
wl pull acme/tiny-model
wl pull acme/tiny-model@<revision-id>
# Files go to ./acme/tiny-model/ (change with --output).
```

`wl pull` verifies the publisher's signature and the torrent's info hashes before downloading, pins the publisher's key on first use, and refuses a head that no longer descends from the last one it pulled. A valid signature shows that the holder of that key published the revision, not who that holder is. `pull` replaces only files that an earlier pull of the same repository wrote, so a new revision updates the folder (local edits to those files are lost) and nothing else is touched. `publish` and `create` leave out `.git`, `.env` and `.env.*` from a folder, and say so. Publishing does not seed: add the written `.torrent` to a BitTorrent client.

A public Hugging Face or ModelScope repository needs no seeder. `wl mirror` downloads it, checks every file, and publishes it with that host as its web seed:

```bash
wl mirror hf-internal-testing/tiny-random-bert acme/tiny-bert
wl mirror --dataset cornell-movie-review-data/rotten_tomatoes acme/rotten-tomatoes
wl mirror --from modelscope Qwen/Qwen2.5-0.5B-Instruct acme/qwen-small
```

## Environment Variables

### Tracker

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `8080` | HTTP listen port |
| `DB_PATH` | `./weightless.db` | SQLite database path |
| `MAX_PEERS` | `50` | Max peers returned per announce |
| `REGISTRY_KEY` | _(required)_ | The tracker will not start without it. POST and DELETE on `/api/registry` and creating a hub publisher require it in the `X-Weightless-Key` header (`wl create --api-key`). `.env.local` works. |
| `TRACKER_SECRET` | _(unset)_ | If set, enables HMAC-SHA256 passkey auth on `/announce` |
| `OPEN_TRACKER` | `false` | If `true`, accepts announces for any info_hash (disables registry-only check) |
| `HUB_URL` | _(unset)_ | If set, periodically syncs per-user upload/download deltas to this URL (see [USAGE_SYNC_SPEC.md](docs/USAGE_SYNC_SPEC.md)). Unset means usage deltas accumulate in RAM only. |
| `GCS_ACCESS_KEY` | — | Litestream GCS credentials |
| `GCS_SECRET_KEY` | — | Litestream GCS credentials |
| `BACKUP_BUCKET` | — | GCS bucket for Litestream replicas |

### CLI (`wl`)

| Variable | Default | Description |
|----------|---------|-------------|
| `WL_TRACKER` | `http://localhost:8080` | Default tracker URL (overridden by `--tracker` flag) |
| `WL_USER_ID` | _(unset)_ | User ID for passkey auth (overridden by `--user-id` flag) |
| `TRACKER_SECRET` | _(unset)_ | Shared secret for signing passkeys (overridden by `--secret` flag) |
| `WL_SOURCE` | _(unset)_ | Source tag injected into torrent info dict |
| `WL_CREATED_BY` | _(unset)_ | "Created by" field in torrent metadata |
| `WL_CONFIG_DIR` | OS config dir + `weightless` | Holds the publisher private key and pinned publisher keys |

## Key Design Decisions

- **Hybrid v1+v2** — Torrents include both SHA-1 pieces (v1) and SHA-256 Merkle trees (v2). Tracker accepts both 20-byte and 32-byte info hashes for broad client compatibility.
- **Zero-CGO** — Pure Go SQLite via `modernc.org/sqlite`. Single static binary, no system deps.
- **Configurable branding** — Source tag and "created by" are set via env vars, not hardcoded. Library users set their own.
- **Registry-only by default** — Tracker rejects unregistered hashes. Set `OPEN_TRACKER=true` for open tracker mode.
- **Public torrents by default** — DHT and PEX enabled. Use `--private` flag to disable.

## Development

```bash
# Run tests
go test ./...

# Run with coverage
go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out

# Lint
go vet ./...
go fmt ./...

# Clean
go clean -cache && rm -f weightless wl weightless.db*
```

## Deployment

**Local:**
```bash
go run ./cmd/tracker/
```

**App Engine:**
```bash
gcloud app deploy
```

**Docker:**
```bash
docker build -t weightless .
docker run -p 8080:8080 weightless
```

Behind a reverse proxy, set `CLIENT_IP_HEADER` to the header in which the proxy passes the client's address (`CF-Connecting-IP` behind Cloudflare). Without it every peer is recorded with the proxy's address and all clients share one rate limit. Name only a header the proxy sets itself, never `X-Forwarded-For`. The image holds no `.env.local`: give the container its environment variables.

**Cloud Run** (with Litestream replication):
```bash
# See scripts/run.sh and litestream.yml
gcloud run deploy weightless --source .
```

## Documentation

- [WHITEPAPER.md](docs/WHITEPAPER.md) — the systems argument: what Weightless is and why the design is sound.
- [RFC-0001](docs/RFC-0001-torrent-signing.md) — proposed Ed25519 hybrid torrent signing scheme (provenance).
- [API_SPEC.md](docs/API_SPEC.md) — full tracker and registry endpoint reference.
- [CLI_SPEC.md](docs/CLI_SPEC.md) — `wl` command reference.
- [PASSKEY_AUTH.md](docs/PASSKEY_AUTH.md) — HMAC passkey scheme.
- [USAGE_SYNC_SPEC.md](docs/USAGE_SYNC_SPEC.md) — tracker-to-Hub usage-sync contract.

## License

MIT
