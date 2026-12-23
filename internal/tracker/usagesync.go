package tracker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

// Usage sync to the Hub, per docs/USAGE_SYNC_SPEC.md.

// usageBatch is one set of deltas under one idempotency key. A retry must send
// the same ID with exactly the same deltas, so a batch is never modified.
type usageBatch struct {
	SyncID string               `json:"sync_id"`
	Deltas map[string]UserUsage `json:"deltas"`
}

// maxDrainBatches bounds how many backlog batches one DrainBacklog call sends.
const maxDrainBatches = 10

func newSyncID() string {
	var b [16]byte
	rand.Read(b[:]) // never fails: crypto/rand crashes the process instead
	return hex.EncodeToString(b[:])
}

// postUsageSync POSTs a batch to the Hub's usage-sync endpoint, authenticated
// with REGISTRY_KEY when one is set. It returns the response status code, or an
// error if the request could not be completed at all.
func postUsageSync(hubURL string, batch usageBatch, timeout time.Duration) (int, error) {
	body, err := json.Marshal(batch)
	if err != nil {
		return 0, fmt.Errorf("marshal usage payload: %w", err)
	}

	req, err := http.NewRequest("POST", hubURL+"/api/internal/usage-sync", bytes.NewBuffer(body))
	if err != nil {
		return 0, fmt.Errorf("create sync request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key := os.Getenv("REGISTRY_KEY"); key != "" {
		req.Header.Set("X-Weightless-Key", key)
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

// nextBatch returns the unacknowledged batch, or snapshots a new one. It
// returns nil when there is nothing to send.
func (s *SwarmState) nextBatch() *usageBatch {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending == nil && len(s.Users) > 0 {
		deltas := make(map[string]UserUsage, len(s.Users))
		for id, usage := range s.Users {
			deltas[id] = *usage
		}
		s.pending = &usageBatch{SyncID: newSyncID(), Deltas: deltas}
	}
	return s.pending
}

// acknowledge removes a delivered (or durably backlogged) batch from RAM.
func (s *SwarmState) acknowledge(batch *usageBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending != batch {
		return // already acknowledged by a concurrent flush
	}
	s.pending = nil
	// Subtract ONLY the amounts in the batch. Deltas that accrued for these
	// users since the snapshot stay in RAM for the next flush.
	for id, sent := range batch.Deltas {
		live := s.Users[id]
		if live == nil {
			continue
		}
		live.Uploaded -= sent.Uploaded
		live.Downloaded -= sent.Downloaded
		if live.Uploaded == 0 && live.Downloaded == 0 {
			delete(s.Users, id)
		}
	}
}

// FlushUsers sends in-memory usage deltas to the external Hub.
// It is resilient: if the Hub is down, it keeps the deltas in RAM to try again later.
func (s *SwarmState) FlushUsers() {
	hubURL := os.Getenv("HUB_URL")
	if hubURL == "" {
		s.mu.RLock()
		accumulating := len(s.Users) > 0
		s.mu.RUnlock()
		if accumulating {
			log.Println("HUB_URL not set, usage deltas accumulating in RAM")
		}
		return
	}

	batch := s.nextBatch()
	if batch == nil {
		return
	}

	status, err := postUsageSync(hubURL, *batch, 5*time.Second)
	if err != nil {
		log.Printf("Hub sync unreachable (%v), holding %d users in RAM", err, len(batch.Deltas))
		return
	}

	if status != http.StatusOK {
		log.Printf("Hub sync returned error %d, backing up to SQLite", status)
		if err := s.backupUsageToDB(*batch); err != nil {
			log.Printf("Failed to back up usage to SQLite (%v), keeping %d users in RAM", err, len(batch.Deltas))
			return
		}
	} else {
		log.Printf("Successfully synced usage for %d users to Hub", len(batch.Deltas))
	}

	s.acknowledge(batch)
}

// backupUsageToDB saves a batch, with its sync_id, to the local SQLite backlog
// for later draining. Returns an error if any row failed to persist, so the
// caller knows the usage was not durably recorded and must not be cleared.
func (s *SwarmState) backupUsageToDB(batch usageBatch) error {
	tx, err := DB.Begin()
	if err != nil {
		return fmt.Errorf("start backlog tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare("INSERT INTO usage_backlog (user_id, uploaded, downloaded, created_at, sync_id) VALUES (?, ?, ?, ?, ?)")
	if err != nil {
		return fmt.Errorf("prepare backlog stmt: %w", err)
	}
	defer stmt.Close()

	now := time.Now().Unix()
	for id, u := range batch.Deltas {
		if _, err := stmt.Exec(id, u.Uploaded, u.Downloaded, now, batch.SyncID); err != nil {
			return fmt.Errorf("insert backlog row for %s: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage backlog: %w", err)
	}
	return nil
}

// oldestBacklogBatch loads the oldest backlogged batch. Rows written before
// sync_id existed are first grouped under a new, persisted ID, so that their
// retries are idempotent too.
func oldestBacklogBatch() (*usageBatch, error) {
	if _, err := DB.Exec(`UPDATE usage_backlog SET sync_id = ? WHERE rowid IN
		(SELECT rowid FROM usage_backlog WHERE sync_id IS NULL OR sync_id = '' LIMIT 100)`, newSyncID()); err != nil {
		return nil, err
	}

	rows, err := DB.Query(`SELECT sync_id, user_id, uploaded, downloaded FROM usage_backlog WHERE sync_id =
		(SELECT sync_id FROM usage_backlog ORDER BY created_at, rowid LIMIT 1)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var batch *usageBatch
	for rows.Next() {
		var syncID, user string
		var u UserUsage
		if err := rows.Scan(&syncID, &user, &u.Uploaded, &u.Downloaded); err != nil {
			return nil, err
		}
		if batch == nil {
			batch = &usageBatch{SyncID: syncID, Deltas: map[string]UserUsage{}}
		}
		// Legacy rows may repeat a user.
		total := batch.Deltas[user]
		total.Uploaded += u.Uploaded
		total.Downloaded += u.Downloaded
		batch.Deltas[user] = total
	}
	return batch, rows.Err()
}

// DrainBacklog attempts to sync the SQLite usage backlog to the external Hub,
// one stored batch per request.
func (s *SwarmState) DrainBacklog() {
	hubURL := os.Getenv("HUB_URL")
	if hubURL == "" {
		return
	}

	for range maxDrainBatches {
		batch, err := oldestBacklogBatch()
		if err != nil {
			log.Printf("DrainBacklog: %v", err)
			return
		}
		if batch == nil {
			return
		}

		status, err := postUsageSync(hubURL, *batch, 10*time.Second)
		if err != nil {
			log.Printf("DrainBacklog: sync error: %v", err)
			return // network error, try again next cycle
		}
		if status != http.StatusOK {
			return // non-200, try again next cycle
		}

		if _, err := DB.Exec("DELETE FROM usage_backlog WHERE sync_id = ?", batch.SyncID); err != nil {
			log.Printf("DrainBacklog: delete synced batch: %v", err)
			return // resent next cycle; the Hub ignores the repeated sync_id
		}
		log.Printf("Drained usage for %d users from backlog to Hub", len(batch.Deltas))
	}
}

// migrateUsageBacklog adds the sync_id column to backlogs created before it.
func migrateUsageBacklog() {
	var n int
	if err := DB.QueryRow("SELECT COUNT(*) FROM pragma_table_info('usage_backlog') WHERE name = 'sync_id'").Scan(&n); err != nil {
		log.Fatalf("Failed to inspect usage_backlog: %v", err)
	}
	if n == 0 {
		if _, err := DB.Exec("ALTER TABLE usage_backlog ADD COLUMN sync_id TEXT DEFAULT ''"); err != nil {
			log.Fatalf("Failed to migrate usage_backlog: %v", err)
		}
	}
}
