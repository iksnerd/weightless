# Weightless API Spec

← [Back to the README](../README.md)

Base URL: `http://localhost:8080` (local) or your deployed tracker URL.

All JSON endpoints return `Content-Type: application/json`.

## Rate Limiting

The API applies a strict IP-based Token Bucket rate limit to prevent abuse:
- **5 requests per second** per IP address
- **10 request burst capacity**

**Exceeding the limit:**
- **`/announce` and `/announce/`:** Returns `200 OK` with a bencoded dictionary: `{"failure reason": "Rate limit exceeded. Please slow down."}`
- **`/scrape` and `/api/...`:** Returns `429 Too Many Requests`.
- **`/`, `/health`, `/metrics`:** Not limited.

Behind a reverse proxy, set `CLIENT_IP_HEADER`, or all clients share the proxy's limit.

---

## Authentication (Passkeys)

Weightless uses path-based **Signed Passkeys** for authenticated tracking. This allows the tracker to identify users and track their up/down ratios without a central database.

### The Announce URL
`GET /announce/{passkey}?info_hash={bin_hash}&...`

- **passkey**: `[user_id].[signature]`
- **Unauthenticated access**: If `TRACKER_SECRET` is not set on the server, the tracker accepts plain `/announce` (with trailing slash optional).
- **Enforcement**: If `TRACKER_SECRET` is set, requests to `/announce` or invalid passkeys return a bencoded failure reason.

### Strict input validation

The tracker fully recognizes the announce request before any business logic runs. Malformed or out-of-range fields are rejected with a typed BEP 3 bencoded `failure reason` (HTTP 200) — no silent fallbacks.

| Field | Rule |
|-------|------|
| `info_hash` | Required. Exactly 20 bytes (v1) or 32 bytes (v2). |
| `peer_id` | Required. Exactly 20 bytes per BEP 3. |
| `port` | Required. Integer 1–65535. |
| `uploaded` / `downloaded` / `left` | If present, non-negative integer. Absent → 0. |
| `event` | If present, one of `started`, `stopped`, `completed`, `paused` (BEP 21 partial seed; treated as a normal update). |
| `numwant` | If present, integer 0–1000. |
| `compact` | If present, `0` or `1`. Default `1` (BEP 23). |

Tracker bencode responses themselves are also bounded (size, depth, list length) on the client side via the shared `internal/bencode` validator — clients ingesting weightless responses will reject pathological replies.

---

## Types

```typescript
interface RegistryEntry {
  info_hash: string;       // hex-encoded SHA-256 v2 hash
  v1_info_hash?: string;   // hex-encoded SHA-1 v1 hash (for hybrid magnet links)
  name: string;            // display name
  verified: boolean;       // false unless the operator sets it in the database
  completions: number;     // total completed downloads
  description?: string;    // dataset/model description
  publisher?: string;      // creator/organization
  license?: string;        // e.g. "MIT", "Apache-2.0", "CC-BY-4.0"
  size?: number;           // file size in bytes
  category?: string;       // e.g. "models", "datasets", "tools"
  tags?: string;           // comma-separated, e.g. "llm,weights,fp16"
  seeders: number;         // live seeder count from swarm
  leechers: number;        // live leecher count from swarm
}
```

---

## Endpoints

### `GET /api/registry?info_hash={hash}`

Lookup a single registry entry by info hash. Accepts either the v2 (SHA-256) hash the entry was registered under or the v1 (SHA-1) hash of a hybrid entry; the same applies to `/api/registry/torrent`, `/api/registry/meta`, and `DELETE`.

**Query params:**
| Param | Required | Description |
|-------|----------|-------------|
| `info_hash` | yes | The hex info hash (v2, or the v1 hash of a hybrid entry) |

**Response:**
- `200` — `RegistryEntry` JSON object
- `400` — Missing info_hash
- `404` — Hash not found

```bash
curl "http://localhost:8080/api/registry?info_hash=bf1a33cb..."
```

```json
{
  "info_hash": "bf1a33cbc65f8e9d018d0666378696f6653d425d727e83ca56e3246083c40615",
  "name": "archive.zip",
  "verified": false,
  "completions": 3,
  "description": "Climate dataset 2026",
  "publisher": "weightless-lab",
  "license": "CC-BY-4.0",
  "size": 236936515,
  "category": "datasets",
  "tags": "climate,2026"
}
```

---

### `GET /api/registry/search`

Search and browse the registry with pagination and sorting.

**Query params (all optional, combine freely):**
| Param | Default | Description |
|-------|---------|-------------|
| `q` | — | Name substring search (case-insensitive LIKE) |
| `category` | — | Exact category match |
| `publisher` | — | Exact publisher match |
| `tags` | — | Tag substring match (searches comma-separated tags) |
| `sort` | `created_at` | Sort order: `created_at`, `completions`, or `seeders` |
| `limit` | `50` | Results per page (max 100) |
| `offset` | `0` | Pagination offset |

**Response headers:**
| Header | Description |
|--------|-------------|
| `X-Total-Count` | Total matching entries (for pagination UI) |

**Response:**
- `200` — `RegistryEntry[]` JSON array (empty `[]` if no matches)

```bash
# Search by name
curl "http://localhost:8080/api/registry/search?q=llama"

# Filter by category, sort by popularity
curl "http://localhost:8080/api/registry/search?category=models&sort=completions"

# Paginate
curl "http://localhost:8080/api/registry/search?limit=20&offset=40"

# Combined
curl "http://localhost:8080/api/registry/search?q=weights&category=models&sort=seeders&limit=10"
```

```json
[
  {
    "info_hash": "bf1a33cb...",
    "name": "Llama Weights v4",
    "verified": true,
    "completions": 42,
    "category": "models",
    "publisher": "meta",
    "seeders": 5,
    "leechers": 2
  },
  {
    "info_hash": "9d0561ef...",
    "name": "Llama Tokenizer",
    "verified": false,
    "completions": 7,
    "seeders": 1,
    "leechers": 0
  }
]
```

---

### `POST /api/registry`

Register or update a torrent entry. Upserts on `info_hash` conflict (updates all fields except `verified` and `completions`).

**Headers:**
| Header | Required | Description |
|--------|----------|-------------|
| `Content-Type` | yes | `application/json` |
| `X-Weightless-Key` | yes | The tracker's `REGISTRY_KEY` |

**Body:**
```json
{
  "info_hash": "bf1a33cb...",
  "name": "My Dataset",
  "description": "Optional description",
  "publisher": "my-org",
  "license": "MIT",
  "size": 1048576,
  "category": "datasets",
  "tags": "climate,2026"
}
```

| Field | Required | Type | Description |
|-------|----------|------|-------------|
| `info_hash` | yes | string | Hex info hash |
| `name` | yes | string | Display name |
| `description` | no | string | Description |
| `publisher` | no | string | Creator/org |
| `license` | no | string | License identifier |
| `size` | no | number | File size in bytes |
| `category` | no | string | Category |
| `tags` | no | string | Comma-separated tags |
| `v1_info_hash` | no | string | Hex SHA-1 hash of a hybrid torrent |
| `torrent_data` | no | string | Base64 `.torrent` file. Without it `/api/registry/torrent` and `/meta` answer 404 |

An update replaces every field in the table, so a field left out is cleared.

**Response:**
- `201` — `{"status": "created"}`
- `400` — Missing required fields or invalid JSON
- `401` — Missing or wrong API key

A blocked hash, whether given or computed from `torrent_data`, is refused with `410`.

**Max body size:** 100 MB

```bash
curl -X POST http://localhost:8080/api/registry \
  -H "Content-Type: application/json" \
  -H "X-Weightless-Key: your-key" \
  -d '{"info_hash":"abc123","name":"Test Dataset","category":"datasets"}'
```

---

### `DELETE /api/registry?info_hash={hash}`

Remove a torrent entry and block the hash from the tracker. Deletes the registry entry, then for both of its hashes (v2 and, for hybrid entries, v1) removes all peers and adds the hash to the blocklist. Blocked hashes are rejected by `/announce` and skipped by `/scrape`. The `info_hash` param may be either hash.

**Query params:**
| Param | Required | Description |
|-------|----------|-------------|
| `info_hash` | yes | The hex info hash to remove and block |
| `reason` | no | Reason for blocking (stored in blocklist) |

**Headers:**
| Header | Required | Description |
|--------|----------|-------------|
| `X-Weightless-Key` | yes | The tracker's `REGISTRY_KEY` |

**Response:**
- `200` — `{"status": "deleted"}`
- `400` — Missing info_hash
- `401` — Missing or wrong API key

```bash
curl -X DELETE "http://localhost:8080/api/registry?info_hash=abc123&reason=dmca" \
  -H "X-Weightless-Key: your-key"
```

---

### `GET /api/registry/torrent?info_hash={hash}`

Download the `.torrent` file associated with a registered hash.

**Query params:**
| Param | Required | Description |
|-------|----------|-------------|
| `info_hash` | yes | The hex info hash (v2 or v1) |

**Response:**
- `200` — Binary `.torrent` file with `Content-Type: application/x-bittorrent`
- `400` — Missing info_hash
- `404` — Torrent file not found
- `410` — The torrent has been taken down

```bash
curl -L "http://localhost:8080/api/registry/torrent?info_hash=bf1a33cb..." -o myfile.torrent
```

---

### `GET /api/registry/meta?info_hash={hash}`

Returns pre-parsed metadata from the stored `.torrent` file as JSON. Useful for displaying file trees and torrent info in a frontend without client-side bencode parsing.

**Query params:**
| Param | Required | Description |
|-------|----------|-------------|
| `info_hash` | yes | The hex info hash (v2 or v1) |

**Response:**
- `200` — JSON metadata object
- `400` — Missing info_hash
- `404` — Torrent not found or no torrent data stored

```bash
curl "http://localhost:8080/api/registry/meta?info_hash=bf1a33cb..."
```

```json
{
  "name": "ImageNet-2026",
  "piece_length": 262144,
  "piece_count": 47,
  "total_size": 12345678,
  "files": [
    {"path": "train/data.bin", "length": 10000000},
    {"path": "test/data.bin", "length": 2345678}
  ]
}
```

BEP 47 pad files are left out of `files` and `total_size`. `piece_count` is the torrent's v1 piece count, which covers the padding, so for multi-file torrents it can exceed `total_size / piece_length` rounded up.

---

### `GET /scrape?info_hash={bin_hash}&info_hash={bin_hash}...`

BEP 48 swarm stats. Each `info_hash` is the raw 20- or 32-byte hash, percent-encoded. Returns a bencoded `files` dict keyed by the raw hash with `complete`, `incomplete`, and `downloaded` counts. Unregistered and blocked hashes are omitted rather than errored.

Limits: at most **100** hashes per request; extras are ignored. Rate-limited like `/announce`.

---

### `GET /health`

Health check for load balancers / readiness probes.

**Response:**
- `200` — `OK` (plain text)
- `503` — `Database unreachable`

---

### `GET /metrics`

Provides real-time tracker operational metrics in Prometheus exposition format. Useful for monitoring load, active swarms, and traffic.

**Response:**
- `200` — Plain text Prometheus metrics

```text
# HELP tracker_announces_total Total number of announce requests handled
tracker_announces_total 1042
# HELP tracker_scrapes_total Total number of scrape requests handled
tracker_scrapes_total 56
# HELP tracker_active_peers Current number of active peers in memory
tracker_active_peers 120
# HELP tracker_registered_torrents Total number of torrents in registry
tracker_registered_torrents 5
# HELP tracker_swarms_total Total number of active swarms
tracker_swarms_total 4
```

---

## Hub: repositories and revisions

A repository `publisher/name` (type `model` or `dataset`) is a chain of immutable, signed revisions, each referencing a registry entry. Publisher names match `^[a-z0-9][a-z0-9-]{1,38}$`; repository names match `^[a-z0-9][a-z0-9._-]{1,95}$` and may not contain `..`. All hub endpoints are rate limited like the registry. Errors are plain text. Request bodies must be a single JSON object with known fields only.

### Revision object

```typescript
interface Revision {
  id: string;            // hex SHA-256 of the signing input
  publisher: string;
  repo: string;
  type: "model" | "dataset";
  parent: string;        // previous revision id, "" for the first
  info_hash: string;     // v2, 64 hex, SHA-256 of the info dict
  v1_info_hash?: string; // 40 hex, SHA-1 of the info dict; required to publish
  message: string;       // UTF-8, <= 1024 bytes, no control characters except \n and \t
  created_at: number;    // Unix seconds, chosen by the publisher
  signature: string;     // 128 hex, Ed25519 over the signing input
}
```

**Signing input:** the ASCII bytes `weightless:revision:v1` followed by the bencoded dictionary with keys `alg` (`"ed25519"`), `created_at` (integer), `info_hash` (32 raw bytes), `message`, `parent` (hex string or empty), `pub` (32 raw bytes), `publisher`, `repo`, `type`, `v` (integer `1`), `v1_info_hash` (20 raw bytes, omitted if empty).

### `POST /api/hub/publishers`

Requires `X-Weightless-Key`. Unlike the registry, it is refused when `REGISTRY_KEY` is unset. Body (max 1 KiB): `{"name": "acme", "public_key": "<64 hex>"}`.

`201` created · `400` invalid · `401` wrong key · `403` `REGISTRY_KEY` unset · `409` name taken (keys cannot be replaced)

### `POST /api/hub/repos/{publisher}/{name}/revisions`

Body (max about 22 MiB): a Revision plus `torrent`, the base64 `.torrent` file (max 16 MiB decoded). No API key: the signature is the authorization. The torrent's info dict must hash to the signed `info_hash` and `v1_info_hash`. The hub registers it in the same transaction, as `publisher/name`; if the hash is already registered, that entry's name, publisher and other metadata are left as they are. Only the info dict is covered by the signature: announce URLs, web seeds and piece layers are not. The first revision (`parent: ""`) creates the repository and fixes its type. `parent` must equal the current head; this is checked and the head moved in one transaction.

`201` `{"id": "..."}` · `400` malformed · `403` bad signature or id · `404` unknown publisher · `409` parent is not the head, or type differs (the message carries the head) · `410` info hash is blocked · `422` torrent missing, malformed or not matching the signed hashes, or the existing registry entry has a different `v1_info_hash`

### `GET /api/hub/repos?type=&limit=20&offset=0`

Lists repositories, most recently published first. `type` is `model` or `dataset`, or omitted for both; `limit` is 1 to 100.

```json
{"total": 1, "repos": [{"publisher": "acme", "name": "tiny", "type": "model", "head": "<revision id>",
  "revisions": 2, "updated_at": 1700000000, "message": "rev"}]}
```

`updated_at` and `message` are the head revision's. A taken-down head has `blocked: true` and an empty `message`. This listing is not signed: verify a revision before trusting it.

### `GET /api/hub/repos/{publisher}/{name}?limit=20&offset=0`

`limit` 1-100, default 20. `history` is newest first; `total` counts all revisions.

```json
{"publisher": "acme", "name": "tiny", "type": "model", "public_key": "...", "head": "...", "total": 2, "history": []}
```

`200` · `400` invalid name or paging · `404` unknown repository

A revision whose `info_hash` or `v1_info_hash` is blocked appears in `history` with `"blocked": true`, its `id`, `parent` and `created_at`, and empty content fields. It may still be the head, and a new revision can follow it.

### `GET /api/hub/repos/{publisher}/{name}/revisions/{id}`

The Revision plus `public_key`. `200` · `400` · `404` · `410` taken down

Clients must not trust `public_key` or the revision on the server's word: verify the signature and pin the key (see `wl pull` in [CLI_SPEC.md](CLI_SPEC.md)).

---

## Magnet Link Format

For building magnet links in the frontend. Hybrid torrents need **both** v1 and v2 hashes:

```
magnet:?xt=urn:btih:{v1_info_hash}&xt=urn:btmh:1220{info_hash}&dn={name}&tr={tracker_announce_url}
```

- `btih` = v1 SHA-1 hash (what Transmission uses to announce)
- `btmh:1220` = v2 SHA-256 hash (multihash prefix 0x12 = sha2-256, 0x20 = 32 bytes)
- Including both ensures all clients can find peers

**Example:**
```
magnet:?xt=urn:btih:04a86f7b2d7463ab...&xt=urn:btmh:1220bf1a33cbc65f8e9d...&dn=archive.zip&tr=http://localhost:8080/announce
```

### Helper (TypeScript):

```typescript
function buildMagnetLink(entry: RegistryEntry, trackerUrl: string): string {
  const announce = `${trackerUrl}/announce`;
  const params = new URLSearchParams();
  if (entry.v1_info_hash) {
    params.append("xt", `urn:btih:${entry.v1_info_hash}`);
  }
  params.append("xt", `urn:btmh:1220${entry.info_hash}`);
  params.append("dn", entry.name);
  params.append("tr", announce);
  return `magnet:?${params.toString()}`;
}
```

---

## Next.js API Route Examples

### `app/api/torrents/route.ts` — List/Search

```typescript
const TRACKER = process.env.TRACKER_URL || "http://localhost:8080";

export async function GET(req: Request) {
  const { searchParams } = new URL(req.url);
  const params = new URLSearchParams();

  if (searchParams.get("q")) params.set("q", searchParams.get("q")!);
  if (searchParams.get("category")) params.set("category", searchParams.get("category")!);

  const res = await fetch(`${TRACKER}/api/registry/search?${params}`);
  const data = await res.json();
  return Response.json(data);
}
```

### `app/api/torrents/[hash]/route.ts` — Single Entry

```typescript
const TRACKER = process.env.TRACKER_URL || "http://localhost:8080";

export async function GET(_: Request, { params }: { params: { hash: string } }) {
  const res = await fetch(`${TRACKER}/api/registry?info_hash=${params.hash}`);
  if (!res.ok) return new Response("Not found", { status: 404 });
  const data = await res.json();
  return Response.json(data);
}
```

### `app/api/torrents/route.ts` — Register (POST)

```typescript
const TRACKER = process.env.TRACKER_URL || "http://localhost:8080";
const API_KEY = process.env.WEIGHTLESS_API_KEY || "";

export async function POST(req: Request) {
  const body = await req.json();

  const res = await fetch(`${TRACKER}/api/registry`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      ...(API_KEY && { "X-Weightless-Key": API_KEY }),
    },
    body: JSON.stringify(body),
  });

  if (!res.ok) {
    const text = await res.text();
    return new Response(text, { status: res.status });
  }

  return Response.json(await res.json(), { status: 201 });
}
```

---

## CORS

The Go tracker does **not** set CORS headers. For local dev with Next.js, either:
1. Proxy through Next.js API routes (recommended, shown above)
2. Or add a CORS middleware to the tracker

---

## Environment Variables (Next.js `.env.local`)

```env
TRACKER_URL=http://localhost:8080
WEIGHTLESS_API_KEY=your-key-here   # the tracker's REGISTRY_KEY
```
