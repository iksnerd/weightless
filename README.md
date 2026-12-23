# Weightless

Weightless distributes model weights, datasets and other large files over BitTorrent. It is a tracker and registry written in Go (SQLite, no cgo) and a CLI, `wl`.

Publishers sign each release of a repository (`publisher/name`), and `wl pull` checks the signature before it downloads. A public Hugging Face or ModelScope repository can be mirrored with that host as its web seed, so nobody has to seed it.

[CLI reference](docs/CLI_SPEC.md) · [API reference](docs/API_SPEC.md) · [White paper](docs/WHITEPAPER.md)

On this page: [Quick start](#quick-start) · [`wl` CLI](#wl-cli) · [Hub repositories](#hub-repositories) · [Deployment](#deployment)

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

# Seed it from here, or open the .torrent in Transmission / qBittorrent
./wl seed "My Dataset.torrent" ./path/to/data
```

To publish signed repositories or mirror a model host, see [Hub repositories](#hub-repositories). There are no prebuilt binaries of the current version; build from source.

## What it does

- **Registry API** — torrents are registered with metadata (name, publisher, license, category, tags). The tracker only serves peers for registered hashes.
- **Signed repositories** — each revision is signed with the publisher's Ed25519 key and points at one torrent. `wl pull` pins the key and refuses a rolled-back history.
- **Mirroring** — `wl mirror` publishes a public Hugging Face or ModelScope repository with the host as its web seed.
- **Hybrid v1+v2** — creates BEP 52 hybrid torrents and accepts both SHA-1 (20-byte) and SHA-256 (32-byte) info hashes on announce/scrape. v1 and v2 clients share the same registry.
- **In-memory swarm state** — peer data lives in RAM for fast announce responses, with periodic background flush to SQLite.
- **Single binary** — Go + SQLite (WAL mode, zero-CGO). No external databases, no message queues.
- **Durable on disposable hosts** — the container replicates SQLite to object storage with Litestream (configured for Google Cloud Storage).
- **Registry-only tracking** — rejects unregistered hashes. No open tracker abuse.

---

## Architecture

```
┌──────────────┐   publish, pull   ┌──────────────────┐   announce   ┌──────────────┐
│  wl CLI      │──────────────────▶│  Tracker         │◀─────────────│  BT clients  │
└──────┬───────┘                   │  registry + hub  │              └──────┬───────┘
       │                           │  swarm state     │                     │
       │                           │  SQLite (WAL)    │                     │
       │                           └──────────────────┘                     │
       │          file data: peer to peer, or from a web seed               │
       └──────────────▶  peers · Hugging Face · ModelScope · HTTP  ◀────────┘
```

The tracker stores metadata and `.torrent` files, never the data itself.

- **In-memory swarms:** peers are kept in RAM and flushed to SQLite every 10 seconds.
- **Registry-only:** an `/announce` for an unregistered hash is rejected.
- **Rate limiting:** a token bucket per client address, 5 requests a second with bursts of 10, on announce, scrape and the API.
- **Passkeys:** signed (HMAC-SHA256) announce URLs attribute traffic to a user without a user table.
- **Usage sync:** per-user deltas go to an external service; failed batches wait in SQLite.
- **Input checks:** announce fields, bencode structure and torrent file paths are validated before use.

**Tracker endpoints:**

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/` | GET | Version string |
| `/announce` | GET | BEP 3/7/52 peer announce (compact format, rate-limited, registry-only) |
| `/scrape` | GET | BEP 48 swarm stats (rate-limited, max 100 hashes per request) |
| `/api/registry` | GET | Lookup torrent metadata by info_hash (v2 or v1 hash) |
| `/api/registry` | POST | Register torrent metadata (JSON body, requires API key) |
| `/api/registry` | DELETE | Takedown: remove entry + block hash (requires API key) |
| `/api/registry/search` | GET | Search registry by name, category, publisher, tags |
| `/api/registry/torrent` | GET | Download .torrent file by info_hash |
| `/api/registry/meta` | GET | Pre-parsed JSON metadata (file tree, piece info, total size) |
| `/api/hub/publishers` | POST | Create a publisher (requires `REGISTRY_KEY`) |
| `/api/hub/repos` | GET | List repositories, most recently published first |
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
| `CLIENT_IP_HEADER` | _(unset)_ | Header in which a reverse proxy passes the client address. See [Deployment](#deployment) |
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
| `HF_ENDPOINT` | `https://huggingface.co` | Hugging Face address used by `wl mirror` |
| `MODELSCOPE_ENDPOINT` | `https://modelscope.cn` | ModelScope address used by `wl mirror` |

## Key Design Decisions

- **Hybrid v1+v2** — Torrents include both SHA-1 pieces (v1) and SHA-256 Merkle trees (v2). Tracker accepts both 20-byte and 32-byte info hashes for broad client compatibility.
- **Zero-CGO** — Pure Go SQLite via `modernc.org/sqlite`. Single static binary, no system deps.
- **Configurable branding** — Source tag and "created by" are set via env vars, not hardcoded. Library users set their own.
- **Registry-only by default** — Tracker rejects unregistered hashes. Set `OPEN_TRACKER=true` for open tracker mode.
- **Public torrents by default** — torrents are not marked private, so other clients may use DHT and PEX (`--private` stops that). `wl` itself does not use DHT.

## Development

| Script (run from the repository root) | What it does |
|---|---|
| `scripts/build.sh` | Builds `weightless` and `wl` |
| `scripts/dev.sh` | Builds, then runs the tracker. Makes up a `REGISTRY_KEY` if none is set and there is no `.env.local` |
| `scripts/test.sh` | Runs the tests with a coverage report |
| `scripts/gen_auth_torrent.sh` | Registers a test torrent on a running tracker and prints its passkey announce URL. Needs `TRACKER_SECRET` and `REGISTRY_KEY` |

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

Every deployment needs `REGISTRY_KEY`. Run one instance: swarm state lives in its memory.

**Local:**
```bash
REGISTRY_KEY=$(openssl rand -hex 32) go run ./cmd/tracker/
```

**Docker, without backups:**
```bash
docker build -t weightless .
docker run -p 8080:8080 -v weightless-data:/data -e REGISTRY_KEY weightless weightless
```

**Docker with Litestream replication** (the image's default command):
```bash
docker run -p 8080:8080 -e REGISTRY_KEY -e BACKUP_BUCKET -e GCS_ACCESS_KEY -e GCS_SECRET_KEY weightless
```

It restores the database from the bucket before starting, and refuses to start if the restore fails or no bucket is set. [litestream.yml](litestream.yml) points at Google Cloud Storage; [scripts/run.sh](scripts/run.sh) is the start script.

**Cloud Run** runs the same image. Set the four variables above and limit it to one instance (`--max-instances 1`):
```bash
gcloud run deploy weightless --source . --max-instances 1
```

`app.yaml` (App Engine) is not usable as it stands: it sets no `REGISTRY_KEY` and keeps the database in `/tmp`, which is lost on restart.

Behind a reverse proxy, set `CLIENT_IP_HEADER` to the header in which the proxy passes the client's address (`CF-Connecting-IP` behind Cloudflare). Without it every peer is recorded with the proxy's address and all clients share one rate limit. Name only a header the proxy sets itself, never `X-Forwarded-For`. The image holds no `.env.local`: give the container its environment variables.

## Documentation

- [WHITEPAPER.md](docs/WHITEPAPER.md) — the systems argument: what Weightless is and why the design is sound.
- [RFC-0001](docs/RFC-0001-torrent-signing.md) — proposed Ed25519 signing of single torrents (not implemented; hub revisions are signed differently).
- [API_SPEC.md](docs/API_SPEC.md) — full tracker and registry endpoint reference.
- [CLI_SPEC.md](docs/CLI_SPEC.md) — `wl` command reference.
- [PASSKEY_AUTH.md](docs/PASSKEY_AUTH.md) — HMAC passkey scheme.
- [USAGE_SYNC_SPEC.md](docs/USAGE_SYNC_SPEC.md) — tracker-to-Hub usage-sync contract.
- Diagrams: [how `wl get` finds metadata](docs/API_REGISTRY_GET.mmd) · [in-memory state and flushing](docs/IN_MEMORY_FLUSH.mmd) · [peer wire states](docs/STATE_MACHINE.mmd).

## License

MIT
