package tracker

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"weightless/internal/torrent"
)

// testRegistryKey overrides REGISTRY_KEY for tests (same pattern as
// testSecret / SetTrackerSecret in auth.go).
var testRegistryKey string

// registryKey returns the write-API key at call time rather than at package
// init, so a key loaded into the environment later (e.g. from .env.local via
// InitConfig -> loadEnv) is honoured.
func registryKey() string {
	if testRegistryKey != "" {
		return testRegistryKey
	}
	return os.Getenv("REGISTRY_KEY")
}

// registryAuthorized checks the X-Weightless-Key header against REGISTRY_KEY.
// Returns true when no key is configured (open write API).
func registryAuthorized(r *http.Request) bool {
	key := registryKey()
	if key == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Weightless-Key")), []byte(key)) == 1
}

// registryLookup is the WHERE clause matching a registry row by either its v2
// (info_hash) or v1 (v1_info_hash) hash. Pass the hash twice as arguments.
const registryLookup = " WHERE info_hash = ? OR v1_info_hash = ?"

type registryEntry struct {
	InfoHash    string `json:"info_hash"`
	V1InfoHash  string `json:"v1_info_hash,omitempty"`
	Name        string `json:"name"`
	Verified    bool   `json:"verified"`
	Completions int    `json:"completions"`
	Description string `json:"description,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
	License     string `json:"license,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Category    string `json:"category,omitempty"`
	Tags        string `json:"tags,omitempty"`
	Seeders     int    `json:"seeders"`
	Leechers    int    `json:"leechers"`
}

// fillSwarmStats populates seeders/leechers from the memory state.
func fillSwarmStats(entries []registryEntry) {
	for i := range entries {
		// 1. Get counts for the primary v2 info_hash (hex)
		s, l := State.GetCounts(entries[i].InfoHash)
		entries[i].Seeders = s
		entries[i].Leechers = l

		// 2. Add counts for the v1 info_hash (hex) if it exists and is different
		if entries[i].V1InfoHash != "" && entries[i].V1InfoHash != entries[i].InfoHash {
			s, l := State.GetCounts(entries[i].V1InfoHash)
			entries[i].Seeders += s
			entries[i].Leechers += l
		}
	}
}

var registryCols = `info_hash, v1_info_hash, name, verified, completions, description, publisher, license, size, category, tags`

func scanRegistryEntry(scanner interface{ Scan(...interface{}) error }) (registryEntry, error) {
	var e registryEntry
	err := scanner.Scan(&e.InfoHash, &e.V1InfoHash, &e.Name, &e.Verified, &e.Completions,
		&e.Description, &e.Publisher, &e.License, &e.Size, &e.Category, &e.Tags)
	return e, err
}

func HandleAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		hash := r.URL.Query().Get("info_hash")
		if hash == "" {
			http.Error(w, "Missing info_hash", http.StatusBadRequest)
			return
		}

		e, err := scanRegistryEntry(DB.QueryRow("SELECT "+registryCols+" FROM registry"+registryLookup, hash, hash))
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}

		entries := []registryEntry{e}
		fillSwarmStats(entries)

		if err := json.NewEncoder(w).Encode(entries[0]); err != nil {
			log.Printf("Error writing API response: %v", err)
		}

	case http.MethodPost:
		if !registryAuthorized(r) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		var body struct {
			InfoHash    string `json:"info_hash"`
			V1InfoHash  string `json:"v1_info_hash"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Publisher   string `json:"publisher"`
			License     string `json:"license"`
			Size        int64  `json:"size"`
			Category    string `json:"category"`
			Tags        string `json:"tags"`
			TorrentData []byte `json:"torrent_data"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 100<<20) // 100MB for torrent data
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "Invalid JSON body", http.StatusBadRequest)
			return
		}
		if body.InfoHash == "" || body.Name == "" {
			http.Error(w, "Missing info_hash or name", http.StatusBadRequest)
			return
		}

		// A taken-down torrent may not return, under its own hashes or others.
		v2, v1 := torrentHashes(body.TorrentData)
		if blocked, err := hashesBlocked(DB, body.InfoHash, body.V1InfoHash, v2, v1); err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		} else if blocked {
			http.Error(w, "info_hash is blocked", http.StatusGone)
			return
		}

		_, err := DB.Exec(
			`INSERT INTO registry (info_hash, v1_info_hash, name, created_at, verified, description, publisher, license, size, category, tags, torrent_data)
			VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(info_hash)
			DO UPDATE SET name=excluded.name, v1_info_hash=excluded.v1_info_hash, description=excluded.description,
				publisher=excluded.publisher, license=excluded.license,
				size=excluded.size, category=excluded.category, tags=excluded.tags,
				torrent_data=excluded.torrent_data`,
			body.InfoHash, body.V1InfoHash, body.Name, time.Now().Unix(),
			body.Description, body.Publisher, body.License, body.Size, body.Category, body.Tags, body.TorrentData)
		if err != nil {
			http.Error(w, "Database error", http.StatusInternalServerError)
			return
		}

		// Update registered count in memory
		var regCount int64
		_ = DB.QueryRow("SELECT COUNT(*) FROM registry").Scan(&regCount)
		metricRegistered.Set(float64(regCount))

		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]string{"status": "created"}); err != nil {
			log.Printf("Error writing API response: %v", err)
		}

	case http.MethodDelete:
		if !registryAuthorized(r) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		hash := r.URL.Query().Get("info_hash")
		if hash == "" {
			http.Error(w, "Missing info_hash", http.StatusBadRequest)
			return
		}

		reason := r.URL.Query().Get("reason")

		// Resolve the row by either hash so a takedown tears down BOTH the v2
		// and v1 swarms of a hybrid torrent, not just the one that was named.
		// If the row is already gone, still block/purge the given hash.
		var v2, v1 string
		err := DB.QueryRow("SELECT info_hash, v1_info_hash FROM registry"+registryLookup, hash, hash).Scan(&v2, &v1)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("Registry lookup error: %v", err)
			http.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		var hashes []string
		for _, h := range []string{hash, v2, v1} {
			if h != "" && !slices.Contains(hashes, h) {
				hashes = append(hashes, h)
			}
		}

		if _, err := DB.Exec("DELETE FROM registry"+registryLookup, hash, hash); err != nil {
			log.Printf("Registry delete error: %v", err)
			http.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		now := time.Now().Unix()
		for _, h := range hashes {
			if _, err := DB.Exec("DELETE FROM peers WHERE info_hash = ?", h); err != nil {
				log.Printf("Peer delete error: %v", err)
				http.Error(w, "Internal error", http.StatusInternalServerError)
				return
			}
			State.mu.Lock()
			delete(State.Peers, h)
			State.mu.Unlock()
			if _, err := DB.Exec("INSERT OR IGNORE INTO blocklist (info_hash, reason, created_at) VALUES (?, ?, ?)",
				h, reason, now); err != nil {
				log.Printf("Blocklist insert error: %v", err)
				http.Error(w, "Internal error", http.StatusInternalServerError)
				return
			}
		}

		// Update registered count in memory
		var regCount int64
		if err := DB.QueryRow("SELECT COUNT(*) FROM registry").Scan(&regCount); err != nil {
			log.Printf("Registry count error: %v", err)
		} else {
			metricRegistered.Set(float64(regCount))
		}

		if err := json.NewEncoder(w).Encode(map[string]string{"status": "deleted"}); err != nil {
			log.Printf("Error writing API response: %v", err)
		}

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func HandleTorrentDownload(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("info_hash")
	if hash == "" {
		http.Error(w, "Missing info_hash", http.StatusBadRequest)
		return
	}

	var data []byte
	var name, rowV2, rowV1 string
	err := DB.QueryRow("SELECT torrent_data, name, info_hash, v1_info_hash FROM registry"+registryLookup, hash, hash).
		Scan(&data, &name, &rowV2, &rowV1)
	if err != nil || len(data) == 0 {
		http.Error(w, "Torrent not found", http.StatusNotFound)
		return
	}

	v2, v1 := torrentHashes(data)
	if blocked, err := hashesBlocked(DB, hash, rowV2, rowV1, v2, v1); err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	} else if blocked {
		http.Error(w, "info_hash is blocked", http.StatusGone)
		return
	}

	w.Header().Set("Content-Type", "application/x-bittorrent")
	// Sanitize the DB-sourced name before interpolating into the header so a
	// quote or control char can't break out of the quoted-string / inject.
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.torrent"`, sanitizeFilename(name)))
	w.Write(data)
}

// sanitizeFilename drops characters that would break out of a quoted-string
// HTTP header value (quotes, backslashes, control chars including CR/LF).
func sanitizeFilename(name string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' || r == '\\' || r == 0x7f {
			return -1
		}
		return r
	}, name)
}

func HandleSearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()

	// Filtering
	where := " WHERE 1=1"
	var args []interface{}

	if v := q.Get("q"); v != "" {
		where += " AND name LIKE ?"
		args = append(args, "%"+v+"%")
	}
	if v := q.Get("category"); v != "" {
		where += " AND category = ?"
		args = append(args, v)
	}
	if v := q.Get("publisher"); v != "" {
		where += " AND publisher = ?"
		args = append(args, v)
	}
	if v := q.Get("tags"); v != "" {
		where += " AND tags LIKE ?"
		args = append(args, "%"+v+"%")
	}

	// Pagination
	limit := 50
	if v := q.Get("limit"); v != "" {
		if l, err := strconv.Atoi(v); err == nil && l > 0 {
			limit = l
			if limit > 100 {
				limit = 100
			}
		}
	}
	offset := 0
	if v := q.Get("offset"); v != "" {
		if o, err := strconv.Atoi(v); err == nil && o >= 0 {
			offset = o
		}
	}

	// Sorting — seeder counts are memory-only (not in SQLite), so they can't be
	// sorted or paginated in SQL. For that path we scan the matching set (capped)
	// and sort + paginate in memory below.
	sortCol := "created_at"
	sortBySeeders := false
	switch q.Get("sort") {
	case "completions":
		sortCol = "completions"
	case "seeders":
		sortBySeeders = true
	}
	const seedersSortScanCap = 1000

	// Get total count
	var total int
	err := DB.QueryRow("SELECT COUNT(*) FROM registry"+where, args...).Scan(&total)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))

	// Main query
	query := "SELECT " + registryCols + " FROM registry" + where
	if sortBySeeders {
		query += fmt.Sprintf(" ORDER BY %s DESC LIMIT %d", sortCol, seedersSortScanCap)
	} else {
		query += fmt.Sprintf(" ORDER BY %s DESC LIMIT %d OFFSET %d", sortCol, limit, offset)
	}

	rows, err := DB.Query(query, args...)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var results []registryEntry
	for rows.Next() {
		e, err := scanRegistryEntry(rows)
		if err != nil {
			log.Printf("Error scanning registry row: %v", err)
			continue
		}
		results = append(results, e)
	}

	if results == nil {
		results = []registryEntry{}
	}

	fillSwarmStats(results)

	// Seeders are memory-only (not in SQLite), so sort then paginate in memory.
	if sortBySeeders {
		if total > seedersSortScanCap {
			log.Printf("seeders sort scanned %d of %d matching rows; ranking may be incomplete", seedersSortScanCap, total)
		}
		sort.Slice(results, func(i, j int) bool {
			return results[i].Seeders > results[j].Seeders
		})
		start := offset
		if start > len(results) {
			start = len(results)
		}
		end := start + limit
		if end > len(results) {
			end = len(results)
		}
		results = results[start:end]
	}

	if err := json.NewEncoder(w).Encode(results); err != nil {
		log.Printf("Error writing search response: %v", err)
	}
}

func HandleMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	hash := r.URL.Query().Get("info_hash")
	if hash == "" {
		http.Error(w, "Missing info_hash", http.StatusBadRequest)
		return
	}

	var data []byte
	err := DB.QueryRow("SELECT torrent_data FROM registry"+registryLookup, hash, hash).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	if len(data) == 0 {
		http.Error(w, "No torrent data available", http.StatusNotFound)
		return
	}

	meta, err := torrent.Parse(data)
	if err != nil {
		http.Error(w, "Error parsing torrent data", http.StatusInternalServerError)
		return
	}
	meta.Files = meta.ContentFiles()

	if err := json.NewEncoder(w).Encode(meta); err != nil {
		log.Printf("Error writing metadata response: %v", err)
	}
}
