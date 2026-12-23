# Stateless Passkey Authentication System

← [Back to the README](../README.md)

This document details the stateless authentication and usage tracking system implemented in the Weightless tracker.

## 1. Overview

To maintain high performance and avoid a central user database bottleneck, Weightless uses **Cryptographic Signed Passkeys**. This allows the tracker to verify user identity and track data usage without performing a database lookup on every BitTorrent announce.

## 2. Passkey Format

The passkey is a string composed of the User ID and an HMAC-SHA256 signature, separated by a dot:

`[USER_ID].[SIGNATURE]`

- **USER_ID**: The unique identifier from Better Auth (e.g., `user_2N7B...`).
- **SIGNATURE**: `hex(hmac_sha256(USER_ID, TRACKER_SECRET))`

### Example
If `USER_ID` is `user_123` and the secret signature is `a1b2c3...`, the passkey is `user_123.a1b2c3...`.

## 3. The Workflow

### Step A: Generation (CLI or Next.js Hub)

**Via `wl` CLI:**
```bash
# Passkey is used for announces when seeding or downloading
TRACKER_SECRET=your-secret wl seed --tracker https://tracker.example --user-id alice data.torrent ./data/
TRACKER_SECRET=your-secret wl get --tracker https://tracker.example --user-id alice "magnet:?xt=urn:btih:..."
```

The CLI reads `TRACKER_SECRET` from env and `--user-id` from the flag (or `WL_USER_ID` env), signs the user ID, and constructs the announce URL: `http://tracker:8080/announce/alice.{hmac_sig}`. It does this only for the tracker set by `--tracker` or `WL_TRACKER`, never for one that only a magnet or torrent names. `wl create` and `wl publish` leave the passkey out of the `.torrent`.

**Via Next.js Hub:**
When a user visits the Hub to get a Magnet link or `.torrent` file, the Next.js backend:
1. Retrieves the `user_id`.
2. Generates the HMAC signature using the shared `TRACKER_SECRET`.
3. Appends the passkey to the tracker URL:
   `http://localhost:8080/announce/user_123.a1b2c3.../`

### Step B: Verification (Go Tracker)
When the BitTorrent client announces:
1. The tracker extracts the passkey from the URL path.
2. It re-calculates the HMAC of the `user_id`.
3. If the signatures match, the announce is accepted. **Zero database queries required.**

Standard BitTorrent clients (Transmission, qBittorrent, etc.) use whatever announce URL they are given. A `.torrent` from `wl` has none with a passkey, so add your passkey announce URL to the client by hand.

### Step C: Usage Tracking (Tiered Resilience)

The "Hub" here is the external billing service at `HUB_URL`, not the repository API. Deltas are kept in three places before they are lost: RAM, a SQLite backlog, and the Hub. A batch that is only in RAM when the tracker exits, because the Hub could not be reached, is lost (see [USAGE_SYNC_SPEC.md](USAGE_SYNC_SPEC.md)).

1.  **Tier 1 (High-Speed RAM)**:
    The tracker calculates the bytes uploaded/downloaded since the last announce and stores these **deltas** in a high-speed RAM map: `map[user_id]Usage`.
2.  **Tier 2 (Resilient Flusher)**:
    Every 10 seconds, the tracker attempts to flush the RAM map to the external Hub (`HUB_URL`) via a batch POST request. If the Hub is unreachable, the deltas stay in RAM and are sent again.
3.  **Tier 3 (SQLite Failover)**:
    If the Hub answers with a status other than 200, the batch moves from RAM into a local SQLite table, `usage_backlog`. It survives a restart, and a container replacement if the database is replicated.
4.  **Tier 4 (The Drainer)**:
    A dedicated background worker periodically attempts to "drain" the `usage_backlog` table back to the Hub once it returns online.

## 4. Implementation Details

- **Auth Logic**: `internal/tracker/auth.go`
- **Path Parsing**: `internal/tracker/announce.go`
- **Usage RAM Map**: `internal/tracker/state.go`
- **Background Flusher**: `cmd/tracker/main.go`

## 5. Hub Integration (TypeScript Example)

To generate valid passkeys in your Next.js app:

```typescript
import { createHmac } from 'crypto';

function generatePasskey(userId: string, secret: string): string {
  const signature = createHmac('sha256', secret)
    .update(userId)
    .digest('hex');
  return `${userId}.${signature}`;
}

// Resulting Tracker URL:
// `http://localhost:8080/announce/${generatePasskey(userId, secret)}`
```

## 6. Security Considerations

1. **Secret Rotation**: Changing the `TRACKER_SECRET` instantly revokes all existing passkeys. This is a powerful "kill switch" for the entire network.
2. **Path Encoding**: We put the passkey in the **URL Path** (not query params) to ensure maximum compatibility with BitTorrent clients that might strip or reorder query parameters.
3. **Delta Tracking**: Only *deltas* are synced. If the tracker is killed, the deltas still in RAM are lost: the last 10 seconds, or more while the Hub is unreachable.
4. **Privacy**: The Better Auth `user_id` is public within the swarm's announce URLs. If absolute privacy is required, the Hub should map `user_id` to a random `internal_id` before signing.
