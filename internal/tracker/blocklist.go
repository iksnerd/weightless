package tracker

import (
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"

	"weightless/internal/torrent"
)

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

// hashesBlocked reports whether any of the hex info hashes has been taken down.
// Empty strings are ignored and case does not matter.
func hashesBlocked(q queryRower, hashes ...string) (bool, error) {
	for _, h := range hashes {
		if h == "" {
			continue
		}
		var n int
		if err := q.QueryRow("SELECT COUNT(*) FROM blocklist WHERE lower(info_hash) = ?", strings.ToLower(h)).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// torrentHashes returns the v2 and v1 info hashes of a .torrent file, or two
// empty strings if it has no recognizable info dict.
func torrentHashes(data []byte) (v2, v1 string) {
	info, err := torrent.ExtractInfoBytes(data)
	if err != nil {
		return "", ""
	}
	sum2, sum1 := sha256.Sum256(info), sha1.Sum(info)
	return hex.EncodeToString(sum2[:]), hex.EncodeToString(sum1[:])
}
