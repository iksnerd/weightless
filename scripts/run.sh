#!/bin/sh

# Restore the database from Litestream if it doesn't exist
if [ ! -f /data/weightless.db ]; then
    echo "Restoring database from replica..."
    # With no replica yet (first run) this succeeds and leaves no database. Any
    # failure stops here: an empty database would be replicated over the backup.
    litestream restore -if-db-not-exists -if-replica-exists /data/weightless.db || {
        echo "Restore failed, not starting." >&2
        exit 1
    }
fi

# Run litestream replicate in the background
echo "Starting Litestream replication..."
litestream replicate -config /etc/litestream.yml &
LITESTREAM_PID=$!

# Start the weightless application in the background
echo "Starting Weightless Tracker..."
weightless &
TRACKER_PID=$!

# Define shutdown handler
_term() {
  echo "Caught SIGTERM, shutting down gracefully..."
  kill -TERM "$TRACKER_PID" 2>/dev/null
  wait "$TRACKER_PID"
  echo "Tracker stopped. Finalizing Litestream replication..."
  kill -TERM "$LITESTREAM_PID" 2>/dev/null
  wait "$LITESTREAM_PID"
  echo "Shutdown complete."
  exit 0
}

# Trap signals
trap _term SIGTERM SIGINT

# Wait for weightless to exit, re-entering wait if interrupted by other child exits
while kill -0 "$TRACKER_PID" 2>/dev/null; do
  wait "$TRACKER_PID" 2>/dev/null || true
done
