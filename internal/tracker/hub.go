package tracker

import (
	"crypto/ed25519"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"weightless/internal/hub"
	"weightless/internal/torrent"
)

// Repository hub: publishers, repositories and signed, immutable revisions that
// point at registry entries.

const (
	maxPublisherBody = 1 << 10
	// The torrent, base64 encoded, plus the signed record (a maximal message,
	// JSON escaped, is about 6 KiB).
	maxPublishBody = (16<<20+2)/3*4 + 16<<10

	defaultHistoryLimit = 20
	maxHistoryLimit     = 100
)

// RegisterHubRoutes mounts the /api/hub endpoints, each rate limited by rl.
func RegisterHubRoutes(mux *http.ServeMux, rl *RateLimiter) {
	mux.HandleFunc("POST /api/hub/publishers", rl.LimitMiddleware(handleCreatePublisher))
	mux.HandleFunc("GET /api/hub/repos", rl.LimitMiddleware(handleListRepos))
	mux.HandleFunc("POST /api/hub/repos/{publisher}/{repo}/revisions", rl.LimitMiddleware(handlePublishRevision))
	mux.HandleFunc("GET /api/hub/repos/{publisher}/{repo}", rl.LimitMiddleware(handleGetRepo))
	mux.HandleFunc("GET /api/hub/repos/{publisher}/{repo}/revisions/{id}", rl.LimitMiddleware(handleGetRevision))
}

func initHubSchema() {
	for _, schema := range []string{
		`CREATE TABLE IF NOT EXISTS hub_publishers (
			name TEXT PRIMARY KEY,
			public_key TEXT NOT NULL,
			created_at INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS hub_repos (
			publisher TEXT NOT NULL,
			name TEXT NOT NULL,
			type TEXT NOT NULL,
			head TEXT NOT NULL,
			created_at INTEGER,
			PRIMARY KEY (publisher, name)
		)`,
		`CREATE TABLE IF NOT EXISTS hub_revisions (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT NOT NULL UNIQUE,
			publisher TEXT NOT NULL,
			repo TEXT NOT NULL,
			parent TEXT NOT NULL,
			info_hash TEXT NOT NULL,
			v1_info_hash TEXT NOT NULL,
			message TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			signature TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_hub_revisions_repo ON hub_revisions(publisher, repo, seq)`,
	} {
		if _, err := DB.Exec(schema); err != nil {
			log.Fatalf("Failed to initialize hub schema: %v", err)
		}
	}
}

// decodeStrict reads exactly one JSON object with known fields into v.
func decodeStrict(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data after JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("Error writing API response: %v", err)
	}
}

func hubDBError(w http.ResponseWriter, err error) {
	log.Printf("Hub database error: %v", err)
	http.Error(w, "Database error", http.StatusInternalServerError)
}

func handleCreatePublisher(w http.ResponseWriter, r *http.Request) {
	// Unlike the registry, this fails closed: with no key configured, anyone
	// could claim any name.
	key := registryKey()
	if key == "" {
		http.Error(w, "Publisher creation is disabled: REGISTRY_KEY is not set", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Weightless-Key")), []byte(key)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var body struct {
		Name      string `json:"name"`
		PublicKey string `json:"public_key"`
	}
	if err := decodeStrict(w, r, maxPublisherBody, &body); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	if !hub.ValidName(body.Name) || !hub.IsHex(body.PublicKey, 2*ed25519.PublicKeySize) {
		http.Error(w, "Invalid name or public_key", http.StatusBadRequest)
		return
	}

	res, err := DB.Exec("INSERT OR IGNORE INTO hub_publishers (name, public_key, created_at) VALUES (?, ?, ?)",
		body.Name, body.PublicKey, time.Now().Unix())
	if err != nil {
		hubDBError(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		http.Error(w, "Publisher already exists", http.StatusConflict)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"status": "created"})
}

// publisherKey returns the publisher's hex key, or "" if there is no publisher.
func publisherKey(name string) (string, error) {
	var key string
	err := DB.QueryRow("SELECT public_key FROM hub_publishers WHERE name = ?", name).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

func handlePublishRevision(w http.ResponseWriter, r *http.Request) {
	publisher, repo := r.PathValue("publisher"), r.PathValue("repo")
	if !hub.ValidName(publisher) || !hub.ValidRepoName(repo) {
		http.Error(w, "Invalid publisher or repository name", http.StatusBadRequest)
		return
	}
	// Look the publisher up before reading a potentially large body.
	keyHex, err := publisherKey(publisher)
	if err != nil {
		hubDBError(w, err)
		return
	}
	if keyHex == "" {
		http.Error(w, "Unknown publisher", http.StatusNotFound)
		return
	}
	pub, err := hex.DecodeString(keyHex)
	if err != nil {
		hubDBError(w, err)
		return
	}

	var req hub.PublishRequest
	if err := decodeStrict(w, r, maxPublishBody, &req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}
	rev := req.Revision
	if err := rev.Validate(); err != nil {
		http.Error(w, "Invalid revision: "+err.Error(), http.StatusBadRequest)
		return
	}
	if rev.Publisher != publisher || rev.Repo != repo {
		http.Error(w, "Body names a different repository than the path", http.StatusBadRequest)
		return
	}
	if err := rev.Verify(pub); err != nil {
		http.Error(w, "Signature rejected: "+err.Error(), http.StatusForbidden)
		return
	}

	size, err := checkRevisionTorrent(rev, req.Torrent)
	if err != nil {
		http.Error(w, "Torrent rejected: "+err.Error(), http.StatusUnprocessableEntity)
		return
	}

	status, msg, err := storeRevision(rev, req.Torrent, size)
	if err != nil {
		hubDBError(w, err)
		return
	}
	if status != http.StatusCreated {
		http.Error(w, msg, status)
		return
	}
	var registered int64
	if err := DB.QueryRow("SELECT COUNT(*) FROM registry").Scan(&registered); err == nil {
		metricRegistered.Set(float64(registered))
	}
	writeJSON(w, status, map[string]string{"id": rev.ID})
}

// checkRevisionTorrent recognizes the uploaded .torrent and confirms it is the
// one the signed hashes name. It returns the content size.
func checkRevisionTorrent(rev hub.Revision, data []byte) (int64, error) {
	info, err := torrent.ExtractInfoBytes(data)
	if err != nil {
		return 0, err
	}
	meta, err := torrent.ParseInfo(info)
	if err != nil {
		return 0, err
	}
	if v2, v1 := torrentHashes(data); v2 != rev.InfoHash || v1 != rev.V1InfoHash {
		return 0, errors.New("its info hashes are not the signed ones")
	}
	return meta.TotalSize, nil
}

// storeRevision moves the repository head from rev.Parent to rev.ID, registers
// the torrent and records rev, atomically. A status other than 201 means
// nothing was written.
func storeRevision(rev hub.Revision, torrentData []byte, size int64) (int, string, error) {
	tx, err := DB.Begin()
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()

	// The compare-and-swap on head is the first statement, so it takes
	// SQLite's write lock before anything is read in this transaction.
	var res sql.Result
	if rev.Parent == "" {
		res, err = tx.Exec("INSERT OR IGNORE INTO hub_repos (publisher, name, type, head, created_at) VALUES (?, ?, ?, ?, ?)",
			rev.Publisher, rev.Repo, rev.Type, rev.ID, time.Now().Unix())
	} else {
		res, err = tx.Exec("UPDATE hub_repos SET head = ? WHERE publisher = ? AND name = ? AND head = ? AND type = ?",
			rev.ID, rev.Publisher, rev.Repo, rev.Parent, rev.Type)
	}
	if err != nil {
		return 0, "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return 0, "", err
	} else if n == 0 {
		var repoType, head string
		err := tx.QueryRow("SELECT type, head FROM hub_repos WHERE publisher = ? AND name = ?",
			rev.Publisher, rev.Repo).Scan(&repoType, &head)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, "", err
		}
		if repoType != "" && repoType != rev.Type {
			return http.StatusConflict, "Repository type is " + repoType + "; head is " + head, nil
		}
		return http.StatusConflict, "Parent is not the current head: " + strconv.Quote(head), nil
	}

	if blocked, err := hashesBlocked(tx, rev.InfoHash, rev.V1InfoHash); err != nil {
		return 0, "", err
	} else if blocked {
		return http.StatusGone, "info_hash is blocked", nil
	}

	// An existing entry keeps its metadata; only missing content is filled in.
	if _, err := tx.Exec(`INSERT INTO registry
		(info_hash, v1_info_hash, name, created_at, verified, publisher, size, category, torrent_data)
		VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?)
		ON CONFLICT(info_hash) DO UPDATE SET
			v1_info_hash = CASE WHEN COALESCE(v1_info_hash, '') = '' THEN excluded.v1_info_hash ELSE v1_info_hash END,
			torrent_data = CASE WHEN COALESCE(length(torrent_data), 0) = 0 THEN excluded.torrent_data ELSE torrent_data END`,
		rev.InfoHash, rev.V1InfoHash, rev.Publisher+"/"+rev.Repo, time.Now().Unix(),
		rev.Publisher, size, rev.Type+"s", torrentData); err != nil {
		return 0, "", err
	}
	var v1 string
	if err := tx.QueryRow("SELECT v1_info_hash FROM registry WHERE info_hash = ?", rev.InfoHash).Scan(&v1); err != nil {
		return 0, "", err
	}
	if v1 != rev.V1InfoHash {
		return http.StatusUnprocessableEntity, "The registry entry has a different v1_info_hash", nil
	}

	if _, err := tx.Exec(`INSERT INTO hub_revisions
		(id, publisher, repo, parent, info_hash, v1_info_hash, message, created_at, signature)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rev.ID, rev.Publisher, rev.Repo, rev.Parent, rev.InfoHash, rev.V1InfoHash,
		rev.Message, rev.CreatedAt, rev.Signature); err != nil {
		return 0, "", err
	}
	if err := tx.Commit(); err != nil {
		return 0, "", err
	}
	return http.StatusCreated, "", nil
}

// revisionSelect reads revisions with their repository type and whether either
// hash has been taken down.
const revisionSelect = `SELECT v.id, v.publisher, v.repo, r.type, v.parent, v.info_hash, v.v1_info_hash,
	v.message, v.created_at, v.signature,
	EXISTS (SELECT 1 FROM blocklist b WHERE lower(b.info_hash) IN (v.info_hash, v.v1_info_hash))
	FROM hub_revisions v JOIN hub_repos r ON r.publisher = v.publisher AND r.name = v.repo
	WHERE v.publisher = ? AND v.repo = ?`

// scanRevision withholds everything about a blocked revision except its place
// in the history.
func scanRevision(row interface{ Scan(...any) error }) (hub.ServedRevision, error) {
	var s hub.ServedRevision
	err := row.Scan(&s.ID, &s.Publisher, &s.Repo, &s.Type, &s.Parent, &s.InfoHash, &s.V1InfoHash,
		&s.Message, &s.CreatedAt, &s.Signature, &s.Blocked)
	if s.Blocked {
		s.InfoHash, s.V1InfoHash, s.Message, s.Signature = "", "", "", ""
	}
	return s, err
}

// queryInt reads an optional integer query parameter within [min, max].
func queryInt(r *http.Request, name string, def, min, max int) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= min && n <= max
}

func handleListRepos(w http.ResponseWriter, r *http.Request) {
	repoType := r.URL.Query().Get("type")
	limit, okLimit := queryInt(r, "limit", defaultHistoryLimit, 1, maxHistoryLimit)
	offset, okOffset := queryInt(r, "offset", 0, 0, 1<<30)
	if (repoType != "" && repoType != "model" && repoType != "dataset") || !okLimit || !okOffset {
		http.Error(w, "Invalid type, limit or offset", http.StatusBadRequest)
		return
	}

	list := hub.RepoList{Repos: []hub.RepoSummary{}}
	if err := DB.QueryRow("SELECT COUNT(*) FROM hub_repos WHERE ? = '' OR type = ?", repoType, repoType).Scan(&list.Total); err != nil {
		hubDBError(w, err)
		return
	}
	rows, err := DB.Query(`SELECT r.publisher, r.name, r.type, r.head,
		(SELECT COUNT(*) FROM hub_revisions c WHERE c.publisher = r.publisher AND c.repo = r.name),
		v.created_at, v.message,
		EXISTS (SELECT 1 FROM blocklist b WHERE lower(b.info_hash) IN (v.info_hash, v.v1_info_hash))
		FROM hub_repos r JOIN hub_revisions v ON v.id = r.head
		WHERE ? = '' OR r.type = ?
		ORDER BY v.seq DESC LIMIT ? OFFSET ?`, repoType, repoType, limit, offset)
	if err != nil {
		hubDBError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var s hub.RepoSummary
		if err := rows.Scan(&s.Publisher, &s.Name, &s.Type, &s.Head, &s.Revisions, &s.UpdatedAt, &s.Message, &s.Blocked); err != nil {
			hubDBError(w, err)
			return
		}
		if s.Blocked {
			s.Message = ""
		}
		list.Repos = append(list.Repos, s)
	}
	if err := rows.Err(); err != nil {
		hubDBError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func handleGetRepo(w http.ResponseWriter, r *http.Request) {
	publisher, name := r.PathValue("publisher"), r.PathValue("repo")
	limit, okLimit := queryInt(r, "limit", defaultHistoryLimit, 1, maxHistoryLimit)
	offset, okOffset := queryInt(r, "offset", 0, 0, 1<<30)
	if !hub.ValidName(publisher) || !hub.ValidRepoName(name) || !okLimit || !okOffset {
		http.Error(w, "Invalid name, limit or offset", http.StatusBadRequest)
		return
	}

	repo := hub.Repo{Publisher: publisher, Name: name, History: []hub.ServedRevision{}}
	err := DB.QueryRow(`SELECT r.type, r.head, p.public_key,
		(SELECT COUNT(*) FROM hub_revisions v WHERE v.publisher = r.publisher AND v.repo = r.name)
		FROM hub_repos r JOIN hub_publishers p ON p.name = r.publisher
		WHERE r.publisher = ? AND r.name = ?`, publisher, name).Scan(&repo.Type, &repo.Head, &repo.PublicKey, &repo.Total)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	if err != nil {
		hubDBError(w, err)
		return
	}

	// A publish can land between the two queries; starting the listing at the
	// head read above keeps history[0] and head consistent.
	rows, err := DB.Query(revisionSelect+
		` AND v.seq <= (SELECT seq FROM hub_revisions WHERE id = ?) ORDER BY v.seq DESC LIMIT ? OFFSET ?`,
		publisher, name, repo.Head, limit, offset)
	if err != nil {
		hubDBError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			hubDBError(w, err)
			return
		}
		repo.History = append(repo.History, rev)
	}
	if err := rows.Err(); err != nil {
		hubDBError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repo)
}

func handleGetRevision(w http.ResponseWriter, r *http.Request) {
	publisher, name, id := r.PathValue("publisher"), r.PathValue("repo"), r.PathValue("id")
	if !hub.ValidName(publisher) || !hub.ValidRepoName(name) || !hub.IsHex(id, 64) {
		http.Error(w, "Invalid name or revision id", http.StatusBadRequest)
		return
	}

	rev, err := scanRevision(DB.QueryRow(revisionSelect+" AND v.id = ?", publisher, name, id))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	if err != nil {
		hubDBError(w, err)
		return
	}
	if rev.Blocked {
		http.Error(w, "Revision has been taken down", http.StatusGone)
		return
	}
	if rev.PublicKey, err = publisherKey(publisher); err != nil {
		hubDBError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rev)
}
