#!/bin/bash
set -e

# Build first
./scripts/build.sh

# The tracker will not start without REGISTRY_KEY. It reads .env.local itself,
# so a key is made up only when there is neither.
if [ -z "${REGISTRY_KEY:-}" ] && [ ! -f .env.local ]; then
    REGISTRY_KEY=$(openssl rand -hex 32)
    export REGISTRY_KEY
    echo "REGISTRY_KEY for this run: $REGISTRY_KEY"
fi

echo "Starting Weightless Tracker locally..."
export DB_PATH="${DB_PATH:-./weightless.db}"
export PORT="${PORT:-8080}"
exec ./weightless
