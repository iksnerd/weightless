package main

// The repository hub commands: keygen, publish, mirror and pull.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"weightless/internal/hub"
	"weightless/internal/source"
	"weightless/internal/torrent"
)

// hubDownload is the `wl get` path; tests replace it to avoid a live swarm.
var hubDownload = runGet

// maxHubResponse bounds a hub API response read by the client.
const maxHubResponse = 1 << 20

// hubHistoryPage is how many revisions are fetched at a time when tracing the
// head's ancestry; a variable so tests can force paging.
var hubHistoryPage = 100

// maxHistoryWalk stops a hub from feeding history pages forever.
const maxHistoryWalk = 100_000

func runHubCommand(command string, args []string) error {
	cmd := flag.NewFlagSet(command, flag.ExitOnError)
	switch command {
	case "keygen":
		out := cmd.String("out", "", "Private key file (default: <config dir>/key)")
		cmd.Parse(args)
		if cmd.NArg() != 0 {
			return errors.New("usage: wl keygen [--out FILE]")
		}
		path, err := keyPathOr(*out)
		if err != nil {
			return err
		}
		return runKeygen(path)

	case "publish":
		var o publishOpts
		cmd.StringVar(&o.trackerURL, "tracker", envOr("WL_TRACKER", "http://localhost:8080"), "Tracker base URL (or set WL_TRACKER env)")
		cmd.StringVar(&o.keyPath, "key", "", "Private key file (default: <config dir>/key)")
		cmd.StringVar(&o.repoType, "type", "", "Repository type: model or dataset (required for a new repository)")
		cmd.StringVar(&o.message, "message", "", "Revision message")
		cmd.StringVar(&o.userID, "user-id", envOr("WL_USER_ID", ""), "Ignored: a .torrent never carries a passkey")
		cmd.StringVar(&o.secret, "secret", envOr("TRACKER_SECRET", ""), "Ignored, for the same reason")
		cmd.IntVar(&o.pieceLen, "piece-length", 0, "Piece length in bytes (power of 2, >= 16384); 0 picks one from the content size")
		cmd.Parse(args)
		if cmd.NArg() != 2 {
			return errors.New("usage: wl publish [flags] <path> publisher/name")
		}
		o.path, o.ref = cmd.Arg(0), cmd.Arg(1)
		var err error
		if o.keyPath, err = keyPathOr(o.keyPath); err != nil {
			return err
		}
		_, err = runPublish(o)
		return err

	case "mirror":
		var o mirrorOpts
		cmd.StringVar(&o.trackerURL, "tracker", envOr("WL_TRACKER", "http://localhost:8080"), "Tracker base URL (or set WL_TRACKER env)")
		cmd.StringVar(&o.keyPath, "key", "", "Private key file (default: <config dir>/key)")
		cmd.StringVar(&o.from, "from", "huggingface", "Provider: "+strings.Join(source.Names(), " or "))
		cmd.BoolVar(&o.dataset, "dataset", false, "The source is a dataset, not a model")
		cmd.StringVar(&o.revision, "revision", "", "Branch, tag or commit (default: the provider's default branch)")
		cmd.StringVar(&o.dir, "dir", "", "Keep the files here (default: a temporary directory)")
		cmd.StringVar(&o.message, "message", "", "Revision message (default: the source and commit)")
		cmd.IntVar(&o.pieceLen, "piece-length", 0, "Piece length in bytes (power of 2, >= 16384); 0 picks one from the content size")
		cmd.Parse(args)
		if cmd.NArg() != 2 {
			return errors.New("usage: wl mirror [flags] ORG/REPO publisher/name")
		}
		o.source, o.ref = cmd.Arg(0), cmd.Arg(1)
		var err error
		if o.keyPath, err = keyPathOr(o.keyPath); err != nil {
			return err
		}
		return runMirror(o)

	case "pull":
		var o pullOpts
		cmd.StringVar(&o.trackerURL, "tracker", envOr("WL_TRACKER", "http://localhost:8080"), "Tracker base URL (or set WL_TRACKER env)")
		cmd.StringVar(&o.outputDir, "output", "", "Output directory (default: publisher/repo)")
		cmd.StringVar(&o.userID, "user-id", envOr("WL_USER_ID", ""), "User ID for passkey auth (or set WL_USER_ID env)")
		cmd.StringVar(&o.secret, "secret", envOr("TRACKER_SECRET", ""), "Tracker secret for passkey signing (or set TRACKER_SECRET env)")
		cmd.Parse(args)
		if cmd.NArg() != 1 {
			return errors.New("usage: wl pull [flags] publisher/name[@revision]")
		}
		o.ref = cmd.Arg(0)
		return runPull(o)
	}
	return fmt.Errorf("unknown command: %s", command)
}

// configDir holds the default private key and the pinned publisher keys.
func configDir() (string, error) {
	if dir := os.Getenv("WL_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate config directory (set WL_CONFIG_DIR): %w", err)
	}
	return filepath.Join(dir, "weightless"), nil
}

func keyPathOr(path string) (string, error) {
	if path != "" {
		return path, nil
	}
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "key"), nil
}

// createExclusive writes a new file readable only by the owner. It fails with
// fs.ErrExist rather than touching an existing file or symlink.
func createExclusive(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(content)
	return errors.Join(werr, f.Close())
}

// runKeygen writes a new Ed25519 seed to path and prints only the public key.
func runKeygen(path string) error {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return fmt.Errorf("generate key: %w", err)
	}
	if err := createExclusive(path, hex.EncodeToString(priv.Seed())+"\n"); err != nil {
		return fmt.Errorf("write private key: %w", err)
	}
	fmt.Printf("Private key: %s (keep it secret; it cannot be recovered)\n", path)
	fmt.Printf("Public key:  %s\n", hex.EncodeToString(pub))
	return nil
}

func loadKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read private key (create one with `wl keygen`): %w", err)
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(seed) != ed25519.SeedSize {
		// Never include the file's contents in the error.
		return nil, fmt.Errorf("%s is not a wl private key", path)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

var errNotFound = errors.New("not found")

// hubRequest sends a request to the hub API and decodes a reply of status want.
func hubRequest(method, endpoint string, body []byte, want int, out any) error {
	req, err := http.NewRequest(method, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHubResponse))
	if err != nil {
		return err
	}
	if resp.StatusCode != want {
		msg := fmt.Sprintf("hub returned %d: %q", resp.StatusCode, strings.TrimSpace(string(data[:min(len(data), 200)])))
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%s: %w", msg, errNotFound)
		}
		return errors.New(msg)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode hub response: %w", err)
	}
	return nil
}

// repoURL builds the API URL of a repository. Both names must already be valid.
func repoURL(trackerURL, publisher, repo string) string {
	return trackerRoot(trackerURL) + "/api/hub/repos/" + publisher + "/" + repo
}

type publishOpts struct {
	path       string
	ref        string
	repoType   string
	message    string
	keyPath    string
	trackerURL string
	userID     string
	secret     string
	pieceLen   int

	// Set by mirror.
	name        string   // torrent name (default: basename of path)
	webSeeds    []string // BEP 19 web seeds
	torrentFile string   // where the .torrent is written (default: <name>.torrent)
}

// runPublish creates a torrent for path, signs a revision pointing at it and
// publishes both; the hub registers the torrent. It returns the revision ID.
func runPublish(o publishOpts) (string, error) {
	publisher, repo, rev, err := hub.ParseRef(o.ref)
	if err != nil {
		return "", err
	}
	if rev != "" {
		return "", errors.New("publish takes publisher/name, without @revision")
	}
	priv, err := loadKey(o.keyPath)
	if err != nil {
		return "", err
	}

	// Find the current head before hashing, so mistakes fail fast.
	endpoint := repoURL(o.trackerURL, publisher, repo)
	var current hub.Repo
	switch err := hubRequest("GET", endpoint+"?limit=1", nil, http.StatusOK, &current); {
	case errors.Is(err, errNotFound):
		if o.repoType == "" {
			return "", fmt.Errorf("%s is a new repository: pass --type model or dataset", o.ref)
		}
	case err != nil:
		return "", err
	case o.repoType == "":
		o.repoType = current.Type
	}

	result, _, name, err := createFromPath(createOpts{path: o.path, name: o.name, webseeds: o.webSeeds, pieceLen: o.pieceLen},
		buildAnnounceURL(o.trackerURL, "", "")) // shared, so no passkey
	if err != nil {
		return "", err
	}

	revision := hub.Revision{
		Publisher:  publisher,
		Repo:       repo,
		Type:       o.repoType,
		Parent:     current.Head,
		InfoHash:   result.InfoHashHex,
		V1InfoHash: result.InfoHashV1Hex,
		Message:    o.message,
		CreatedAt:  time.Now().Unix(),
	}
	if err := revision.Sign(priv); err != nil {
		return "", err
	}
	body, err := json.Marshal(hub.PublishRequest{Revision: revision, Torrent: result.TorrentBytes})
	if err != nil {
		return "", err
	}

	// The .torrent is what the publisher seeds with.
	outFile := name + ".torrent"
	if o.torrentFile != "" {
		outFile = o.torrentFile
	}
	if err := os.WriteFile(outFile, result.TorrentBytes, 0644); err != nil {
		return "", fmt.Errorf("write torrent file: %w", err)
	}
	var published struct {
		ID string `json:"id"`
	}
	if err := hubRequest("POST", endpoint+"/revisions", body, http.StatusCreated, &published); err != nil {
		return "", fmt.Errorf("publish revision: %w", err)
	}

	fmt.Printf("\nPublished %s/%s@%s\n", publisher, repo, revision.ID)
	if len(o.webSeeds) > 0 {
		fmt.Printf("Served by the web seed %s\n", o.webSeeds[0])
	} else {
		fmt.Printf("Seed %s with your BitTorrent client, pointed at %s\n", outFile, o.path)
	}
	return revision.ID, nil
}

type pullOpts struct {
	ref        string
	trackerURL string
	outputDir  string
	userID     string
	secret     string
}

// runPull fetches a revision, verifies it against the publisher's pinned key
// and the registry's torrent, and only then downloads it.
func runPull(o pullOpts) error {
	publisher, repo, want, err := hub.ParseRef(o.ref)
	if err != nil {
		return err
	}
	rev, keyHex, err := fetchRevision(repoURL(o.trackerURL, publisher, repo), want)
	if err != nil {
		return err
	}

	// The signature must cover the repository the user asked for, whatever
	// the server says.
	if rev.Publisher != publisher || rev.Repo != repo || (want != "" && rev.ID != want) {
		return errors.New("the hub returned a different revision than requested")
	}
	if !hub.IsHex(keyHex, 2*ed25519.PublicKeySize) {
		return errors.New("the hub returned a malformed publisher key")
	}
	pin, err := pinPath(o.trackerURL, publisher)
	if err != nil {
		return err
	}
	if err := checkPin(pin, keyHex); err != nil {
		return err
	}
	pub, _ := hex.DecodeString(keyHex) // recognized above
	if err := rev.Verify(pub); err != nil {
		return fmt.Errorf("revision verification failed: %w", err)
	}

	// Without an explicit revision, refuse a head that dropped what we saw.
	seen := ""
	if want == "" {
		if seen, err = seenPath(o.trackerURL, publisher, repo); err != nil {
			return err
		}
		if err := checkDescends(repoURL(o.trackerURL, publisher, repo), rev, seen, pub); err != nil {
			return err
		}
	}

	// The download path announces and verifies pieces with v1.
	if rev.V1InfoHash == "" {
		return errors.New("revision has no v1 info hash; cannot download it")
	}
	params := url.Values{}
	params.Add("xt", "urn:btih:"+rev.V1InfoHash)
	params.Add("xt", "urn:btmh:1220"+rev.InfoHash)
	params.Set("dn", repo)
	params.Set("tr", trackerRoot(o.trackerURL)+"/announce")
	magnet := "magnet:?" + params.Encode()

	if err := checkTorrent(o.trackerURL, magnet); err != nil {
		return err
	}
	if err := writePin(pin, keyHex); err != nil {
		return err
	}
	if seen != "" {
		if err := writeSeen(seen, rev.ID); err != nil {
			return err
		}
	}

	fingerprint := sha256.Sum256(pub)
	fmt.Printf("Verified %s/%s@%s\n  signed by pinned key sha256:%x\n", publisher, repo, rev.ID, fingerprint[:16])
	if rev.Message != "" {
		fmt.Printf("  %s\n", rev.Message)
	}
	outDir := o.outputDir
	if outDir == "" {
		outDir = filepath.Join(publisher, repo)
	}
	return hubDownload(getOpts{
		magnetURI:  magnet,
		trackerURL: o.trackerURL,
		outputDir:  outDir,
		owner:      publisher + "/" + repo,
		userID:     o.userID,
		secret:     o.secret,
	})
}

// fetchRevision returns the named revision, or the head when id is empty, with
// the publisher's public key.
func fetchRevision(endpoint, id string) (hub.Revision, string, error) {
	if id != "" {
		var served hub.ServedRevision
		if err := hubRequest("GET", endpoint+"/revisions/"+id, nil, http.StatusOK, &served); err != nil {
			return hub.Revision{}, "", err
		}
		return served.Revision, served.PublicKey, nil
	}
	var repo hub.Repo
	if err := hubRequest("GET", endpoint+"?limit=1", nil, http.StatusOK, &repo); err != nil {
		return hub.Revision{}, "", err
	}
	if len(repo.History) == 0 || repo.History[0].ID != repo.Head {
		return hub.Revision{}, "", errors.New("the hub's history does not contain the head revision")
	}
	// Do not quietly fall back to an older revision.
	if repo.History[0].Blocked {
		return hub.Revision{}, "", errors.New("the head revision has been taken down")
	}
	return repo.History[0].Revision, repo.PublicKey, nil
}

// checkTorrent confirms that the registry's torrent for the magnet hashes to
// the signed info hashes.
func checkTorrent(trackerURL, magnet string) error {
	mag, err := torrent.ParseMagnet(magnet)
	if err != nil {
		return err
	}
	data, err := fetchTorrent(trackerURL, mag.BestHash())
	if err != nil {
		return fmt.Errorf("fetch torrent: %w", err)
	}
	info, err := torrent.ExtractInfoBytes(data)
	if err != nil {
		return err
	}
	return torrent.VerifyInfoHash(info, mag)
}

// trackerID names a tracker in client state filenames.
func trackerID(trackerURL string) string {
	sum := sha256.Sum256([]byte(trackerRoot(trackerURL)))
	return hex.EncodeToString(sum[:8])
}

// pinPath names the file pinning one publisher's key on one tracker.
func pinPath(trackerURL, publisher string) (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "pins", trackerID(trackerURL)+"-"+publisher), nil
}

// seenPath names the file holding the last head pulled from one repository.
// Both names must already be valid, which keeps them inside the directory.
func seenPath(trackerURL, publisher, repo string) (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "seen", trackerID(trackerURL), publisher, repo), nil
}

// checkDescends fails unless head is, or descends from, the revision recorded
// at path. Each link is verified against pub, so the hub cannot invent one.
func checkDescends(endpoint string, head hub.Revision, path string, pub ed25519.PublicKey) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read last seen revision: %w", err)
	}
	seen := strings.TrimSpace(string(data))
	if seen == head.ID {
		return nil
	}
	refuse := func(why string) error {
		return fmt.Errorf("head %s does not provably descend from %s, the last revision seen: %s. The hub may have rolled back or forked the history. Pull an explicit @revision, or delete %s if you have confirmed the change with the publisher", head.ID, seen, why, path)
	}

	next := head.Parent
	for offset := 0; next != seen; {
		if next == "" {
			return refuse("it is not among its ancestors")
		}
		var page hub.Repo
		url := fmt.Sprintf("%s?limit=%d&offset=%d", endpoint, hubHistoryPage, offset)
		if err := hubRequest("GET", url, nil, http.StatusOK, &page); err != nil {
			return err
		}
		if len(page.History) == 0 || offset > maxHistoryWalk {
			return refuse("an ancestor is missing from the history")
		}
		offset += len(page.History)
		for _, r := range page.History {
			if r.ID != next || next == seen {
				continue
			}
			// A stub carries only the hub's word for its parent.
			if r.Blocked {
				return refuse("an ancestor was taken down, so the chain cannot be verified")
			}
			if r.Publisher != head.Publisher || r.Repo != head.Repo || r.Verify(pub) != nil {
				return refuse("an ancestor failed verification")
			}
			next = r.Parent
		}
	}
	return nil
}

// writeSeen replaces the recorded head.
func writeSeen(path, id string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("record seen revision: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".seen-*")
	if err != nil {
		return fmt.Errorf("record seen revision: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	_, werr := tmp.WriteString(id + "\n")
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return fmt.Errorf("record seen revision: %w", err)
	}
	return os.Rename(tmp.Name(), path)
}

// checkPin fails if a different key is already pinned at path.
func checkPin(path, keyHex string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read pinned key: %w", err)
	}
	if pinned := strings.TrimSpace(string(data)); pinned != keyHex {
		return fmt.Errorf("publisher key has changed: pinned %q, hub now serves %s. If you have confirmed the change with the publisher, delete %s", pinned, keyHex, path)
	}
	return nil
}

// writePin trusts keyHex on first use.
func writePin(path, keyHex string) error {
	err := createExclusive(path, keyHex+"\n")
	if errors.Is(err, fs.ErrExist) {
		return checkPin(path, keyHex) // pinned earlier, or by a concurrent pull
	}
	if err != nil {
		return fmt.Errorf("pin publisher key: %w", err)
	}
	fmt.Printf("Pinned publisher key %s (first use)\n", keyHex)
	return nil
}
