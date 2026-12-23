// Package hub defines the signed repository-revision record shared by the
// tracker (which verifies it) and the wl CLI (which signs and re-verifies it).
package hub

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zeebo/bencode"
)

const (
	// signingPrefix domain-separates revision signatures from every other
	// signed bencode, including RFC-0001 torrent signatures.
	signingPrefix = "weightless:revision:v1"

	TypeModel   = "model"
	TypeDataset = "dataset"

	// MaxMessageLen bounds a revision message, in bytes.
	MaxMessageLen = 1024
)

var (
	publisherRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}$`)
	repoRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,95}$`)
)

// ValidName reports whether s is a legal publisher name.
func ValidName(s string) bool { return publisherRE.MatchString(s) }

// ValidRepoName reports whether s is a legal repository name. "..", which
// could traverse a path, is excluded.
func ValidRepoName(s string) bool { return repoRE.MatchString(s) && !strings.Contains(s, "..") }

// ValidType reports whether s is a legal repository type.
func ValidType(s string) bool { return s == TypeModel || s == TypeDataset }

// IsHex reports whether s is exactly n lowercase hex characters.
func IsHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// ParseRef splits "publisher/name[@revision]".
func ParseRef(ref string) (publisher, repo, revision string, err error) {
	path, rev, hasRev := strings.Cut(ref, "@")
	publisher, repo, _ = strings.Cut(path, "/")
	if !ValidName(publisher) || !ValidRepoName(repo) || (hasRev && !IsHex(rev, 64)) {
		return "", "", "", fmt.Errorf("invalid repository reference %q: want publisher/name[@revision]", ref)
	}
	return publisher, repo, rev, nil
}

// Revision is one immutable, signed state of a repository.
type Revision struct {
	ID         string `json:"id"`
	Publisher  string `json:"publisher"`
	Repo       string `json:"repo"`
	Type       string `json:"type"`
	Parent     string `json:"parent"` // previous revision ID; empty for the first
	InfoHash   string `json:"info_hash"`
	V1InfoHash string `json:"v1_info_hash,omitempty"`
	Message    string `json:"message"`
	CreatedAt  int64  `json:"created_at"`
	Signature  string `json:"signature"`
}

// Validate recognizes every signed field. It does not check ID or Signature.
func (r Revision) Validate() error {
	switch {
	case !ValidName(r.Publisher):
		return errors.New("invalid publisher name")
	case !ValidRepoName(r.Repo):
		return errors.New("invalid repository name")
	case !ValidType(r.Type):
		return errors.New("type must be model or dataset")
	case r.Parent != "" && !IsHex(r.Parent, 64):
		return errors.New("parent must be empty or 64 hex characters")
	case !IsHex(r.InfoHash, 64):
		return errors.New("info_hash must be 64 lowercase hex characters")
	case r.V1InfoHash != "" && !IsHex(r.V1InfoHash, 40):
		return errors.New("v1_info_hash must be empty or 40 lowercase hex characters")
	case r.CreatedAt <= 0:
		return errors.New("created_at must be a positive Unix time")
	case len(r.Message) > MaxMessageLen || !utf8.ValidString(r.Message):
		return fmt.Errorf("message must be UTF-8 of at most %d bytes", MaxMessageLen)
	}
	// The message is printed to terminals, so no escape sequences.
	for _, c := range r.Message {
		if unicode.IsControl(c) && c != '\n' && c != '\t' {
			return errors.New("message contains control characters")
		}
	}
	return nil
}

// SigningInput is the canonical byte string the signature and ID cover.
func (r Revision) SigningInput(pub ed25519.PublicKey) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("invalid public key length")
	}
	v2, _ := hex.DecodeString(r.InfoHash) // recognized by Validate
	stmt := map[string]interface{}{
		"alg":        "ed25519",
		"created_at": r.CreatedAt,
		"info_hash":  v2,
		"message":    r.Message,
		"parent":     r.Parent,
		"pub":        []byte(pub),
		"publisher":  r.Publisher,
		"repo":       r.Repo,
		"type":       r.Type,
		"v":          1,
	}
	if r.V1InfoHash != "" {
		v1, _ := hex.DecodeString(r.V1InfoHash)
		stmt["v1_info_hash"] = v1
	}
	enc, err := bencode.EncodeBytes(stmt)
	if err != nil {
		return nil, fmt.Errorf("encode revision: %w", err)
	}
	return append([]byte(signingPrefix), enc...), nil
}

func revisionID(input []byte) string {
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])
}

// Sign fills in ID and Signature.
func (r *Revision) Sign(priv ed25519.PrivateKey) error {
	input, err := r.SigningInput(priv.Public().(ed25519.PublicKey))
	if err != nil {
		return err
	}
	r.ID = revisionID(input)
	r.Signature = hex.EncodeToString(ed25519.Sign(priv, input))
	return nil
}

// Verify checks that ID matches the signed fields and that Signature was made
// over them by the holder of pub.
func (r Revision) Verify(pub ed25519.PublicKey) error {
	input, err := r.SigningInput(pub)
	if err != nil {
		return err
	}
	if r.ID != revisionID(input) {
		return errors.New("revision id does not match its contents")
	}
	sig, err := hex.DecodeString(r.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, input, sig) {
		return errors.New("invalid signature")
	}
	return nil
}

// PublishRequest is the body that publishes a revision: the signed record and
// the .torrent it names. The signature covers the torrent's info dict through
// the two info hashes.
type PublishRequest struct {
	Revision
	Torrent []byte `json:"torrent"`
}

// ServedRevision is a revision as the API returns it. A taken-down revision
// keeps only ID, Parent and CreatedAt, with Blocked set.
type ServedRevision struct {
	Revision
	Blocked   bool   `json:"blocked,omitempty"`
	PublicKey string `json:"public_key,omitempty"`
}

// Repo is the response of GET /api/hub/repos/{publisher}/{name}.
type Repo struct {
	Publisher string           `json:"publisher"`
	Name      string           `json:"name"`
	Type      string           `json:"type"`
	PublicKey string           `json:"public_key"`
	Head      string           `json:"head"`
	Total     int              `json:"total"`
	History   []ServedRevision `json:"history"` // newest first
}

// RepoSummary is one repository in the response of GET /api/hub/repos.
// UpdatedAt and Message are the head revision's; a taken-down head has Blocked
// set and no Message.
type RepoSummary struct {
	Publisher string `json:"publisher"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Head      string `json:"head"`
	Revisions int    `json:"revisions"`
	UpdatedAt int64  `json:"updated_at"`
	Message   string `json:"message"`
	Blocked   bool   `json:"blocked,omitempty"`
}

// RepoList is the response of GET /api/hub/repos.
type RepoList struct {
	Total int           `json:"total"`
	Repos []RepoSummary `json:"repos"` // most recently published first
}
