#!/bin/bash
# Creates and registers a test torrent on a local tracker that requires passkeys.
# Start the tracker first, with the same TRACKER_SECRET and REGISTRY_KEY.
set -euo pipefail

: "${TRACKER_SECRET:?set it to the TRACKER_SECRET of the running tracker}"
: "${REGISTRY_KEY:?set it to the REGISTRY_KEY of the running tracker}"
USER_ID="${USER_ID:-user_dev_123}"
TRACKER_BASE="${TRACKER_BASE:-http://localhost:8080}"
DATA_FILE="auth-test-data.bin"

echo "--- 1. Signing a passkey ---"
SIGNATURE=$(printf '%s' "$USER_ID" | openssl dgst -sha256 -hmac "$TRACKER_SECRET" | awk '{print $NF}')
ANNOUNCE_URL="$TRACKER_BASE/announce/$USER_ID.$SIGNATURE"

echo -e "\n--- 2. Building tools ---"
./scripts/build.sh

echo -e "\n--- 3. Creating test data ---"
if [ ! -f "$DATA_FILE" ]; then
    dd if=/dev/urandom of="$DATA_FILE" bs=1048576 count=10
    echo "Created 10MB test file: $DATA_FILE"
else
    echo "Using existing test file: $DATA_FILE"
fi

echo -e "\n--- 4. Creating and registering the torrent ---"
# wl create exits 0 when registration fails, so look for the confirmation.
OUTPUT=$(./wl create \
    --tracker "$TRACKER_BASE" \
    --api-key "$REGISTRY_KEY" \
    --publisher "Weightless-Dev" \
    --description "Test data for Weightless passkey authentication." \
    --comment "Automated test swarm" \
    "$DATA_FILE" 2>&1)
echo "$OUTPUT"
if ! grep -q "^Registered with" <<<"$OUTPUT"; then
    echo "The tracker did not register the torrent." >&2
    exit 1
fi

echo -e "\n--- Done ---"
echo "Seed it:   ./wl seed --tracker $TRACKER_BASE --user-id $USER_ID $DATA_FILE.torrent $DATA_FILE"
echo "           (wl seed reads TRACKER_SECRET and signs the passkey itself)"
echo "Or open $DATA_FILE.torrent in another client and add this announce URL:"
echo "           $ANNOUNCE_URL"
echo "Check the tracker: curl -s $TRACKER_BASE/metrics | grep tracker_active_peers"
