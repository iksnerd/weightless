package tracker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type syncBatch struct {
	SyncID string               `json:"sync_id"`
	Deltas map[string]UserUsage `json:"deltas"`
}

// fakeHub applies each sync_id once, as USAGE_SYNC_SPEC §4 requires. respond,
// when set, decides the reply after the batch has been applied.
type fakeHub struct {
	// mu orders the handler against the test: a dropped response does not.
	mu      sync.Mutex
	totals  map[string]UserUsage
	applied map[string]bool
	seen    []syncBatch
	respond func(w http.ResponseWriter)
}

// setRespond changes how later batches are answered. Taking the lock also
// makes what earlier handlers recorded safe for the test to read.
func (h *fakeHub) setRespond(f func(http.ResponseWriter)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.respond = f
}

func newFakeHub(t *testing.T) *fakeHub {
	h := &fakeHub{totals: map[string]UserUsage{}, applied: map[string]bool{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b syncBatch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.SyncID == "" {
			t.Errorf("bad batch %+v: %v", b, err)
		}
		h.mu.Lock()
		defer h.mu.Unlock() // runs on dropResponse's panic too
		h.seen = append(h.seen, b)
		if !h.applied[b.SyncID] {
			h.applied[b.SyncID] = true
			for id, u := range b.Deltas {
				total := h.totals[id]
				total.Uploaded += u.Uploaded
				total.Downloaded += u.Downloaded
				h.totals[id] = total
			}
		}
		if h.respond != nil {
			h.respond(w)
		}
	}))
	t.Cleanup(ts.Close)
	t.Setenv("HUB_URL", ts.URL)
	return h
}

func resetUsage(t *testing.T) {
	DB = SetupTestDB(t)
	t.Cleanup(func() { DB.Close() })
	State.mu.Lock()
	State.Users = make(map[string]*UserUsage)
	State.pending = nil
	State.mu.Unlock()
}

// dropResponse kills the connection after the Hub has applied the batch.
func dropResponse(http.ResponseWriter) { panic(http.ErrAbortHandler) }

func TestUsageSyncLostResponseDoesNotDoubleCount(t *testing.T) {
	resetUsage(t)
	h := newFakeHub(t)

	State.TrackUsage("u1", 100, 10)
	h.setRespond(dropResponse)
	State.FlushUsers()
	h.setRespond(nil)
	State.TrackUsage("u1", 5, 1) // accrues while the batch is unacknowledged
	State.FlushUsers()           // retry of the first batch
	State.FlushUsers()           // the new delta

	if got := h.totals["u1"]; got != (UserUsage{Uploaded: 105, Downloaded: 11}) {
		t.Fatalf("hub total = %+v, want 105/11", got)
	}
	if h.seen[0].SyncID != h.seen[1].SyncID || h.seen[1].SyncID == h.seen[2].SyncID {
		t.Errorf("sync ids: %q %q %q", h.seen[0].SyncID, h.seen[1].SyncID, h.seen[2].SyncID)
	}
	if len(State.Users) != 0 {
		t.Errorf("RAM not cleared: %v", State.Users)
	}
}

func TestUsageSyncBacklogKeepsSyncID(t *testing.T) {
	resetUsage(t)
	h := newFakeHub(t)
	h.setRespond(func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })

	// Applied, but answered with 502: the batch goes to the backlog.
	State.TrackUsage("u1", 100, 0)
	State.FlushUsers()
	State.TrackUsage("u1", 7, 0)
	State.FlushUsers() // a second, separate backlog batch

	// Drain whose response is lost, then a clean drain.
	h.setRespond(dropResponse)
	State.DrainBacklog()
	h.setRespond(nil)
	State.DrainBacklog()

	if got := h.totals["u1"].Uploaded; got != 107 {
		t.Fatalf("hub total = %d, want 107", got)
	}
	var rows int
	DB.QueryRow("SELECT COUNT(*) FROM usage_backlog").Scan(&rows)
	if rows != 0 {
		t.Errorf("backlog rows left: %d", rows)
	}
}

func TestUsageSyncMigratesLegacyBacklog(t *testing.T) {
	resetUsage(t)
	// Schema and rows as written by the previous release.
	for _, q := range []string{
		"DROP TABLE usage_backlog",
		"CREATE TABLE usage_backlog (user_id TEXT, uploaded INTEGER DEFAULT 0, downloaded INTEGER DEFAULT 0, created_at INTEGER)",
		"INSERT INTO usage_backlog VALUES ('u1', 3, 0, 1)",
		"INSERT INTO usage_backlog VALUES ('u1', 4, 0, 2)",
	} {
		if _, err := DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	migrateUsageBacklog()
	migrateUsageBacklog() // idempotent

	h := newFakeHub(t)
	h.setRespond(dropResponse)
	State.DrainBacklog()
	h.setRespond(nil)
	State.DrainBacklog()

	if got := h.totals["u1"].Uploaded; got != 7 {
		t.Fatalf("hub total = %d, want 7", got)
	}
}
