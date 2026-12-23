package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zeebo/bencode"

	wbencode "weightless/internal/bencode"
	"weightless/internal/client"
	"weightless/internal/torrent"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// Set via ldflags: -X main.version=... -X main.commit=... -X main.date=...
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: wl <command> [arguments]")
		fmt.Fprintln(os.Stderr, "Commands: create, get, seed, keygen, publish, mirror, pull, version")
		os.Exit(1)
	}

	switch os.Args[1] {
	case "version":
		fmt.Printf("wl %s (%s) built %s\n", version, commit, date)
		return
	case "create":
		createCmd := flag.NewFlagSet("create", flag.ExitOnError)
		name := createCmd.String("name", "", "Display name for the torrent")
		tracker := createCmd.String("tracker", envOr("WL_TRACKER", "http://localhost:8080"), "Tracker base URL (or set WL_TRACKER env)")
		pieceLen := createCmd.Int("piece-length", 0, "Piece length in bytes (power of 2, >= 16384); 0 picks one from the content size")
		apiKey := createCmd.String("api-key", "", "API key for registry authentication")
		userID := createCmd.String("user-id", envOr("WL_USER_ID", ""), "Ignored: a .torrent never carries a passkey")
		secret := createCmd.String("secret", envOr("TRACKER_SECRET", ""), "Ignored, for the same reason")
		private := createCmd.Bool("private", false, "Disable DHT/PEX (make weightless the sole authority)")
		description := createCmd.String("description", "", "Description of the dataset/model")
		publisher := createCmd.String("publisher", "", "Publisher or organization")
		license := createCmd.String("license", "", "License (e.g. MIT, CC-BY-4.0)")
		category := createCmd.String("category", "", "Category (e.g. models, datasets)")
		tags := createCmd.String("tags", "", "Comma-separated tags")
		comment := createCmd.String("comment", "", "Optional comment in the torrent file")
		stream := createCmd.String("stream", "", "Torrentify a remote http(s) URL without downloading it (carried as a web seed)")
		var webseeds stringSlice
		createCmd.Var(&webseeds, "webseed", "BEP 19 web seed URL (HTTP origin fallback); repeatable")
		createCmd.Parse(os.Args[2:])

		srcPath := createCmd.Arg(0)
		if srcPath == "" && *stream == "" {
			log.Fatal("Provide a path or --stream URL: wl create [--name NAME] <path> | wl create --stream <url>")
		}
		if srcPath != "" && *stream != "" {
			log.Fatal("Provide either a path or --stream, not both")
		}

		opts := createOpts{
			path:        srcPath,
			stream:      *stream,
			name:        *name,
			trackerURL:  *tracker,
			pieceLen:    *pieceLen,
			apiKey:      *apiKey,
			userID:      *userID,
			secret:      *secret,
			private:     *private,
			description: *description,
			publisher:   *publisher,
			license:     *license,
			category:    *category,
			tags:        *tags,
			comment:     *comment,
			webseeds:    webseeds,
		}

		if err := runCreate(opts); err != nil {
			log.Fatal(err)
		}
	case "get":
		getCmd := flag.NewFlagSet("get", flag.ExitOnError)
		tracker := getCmd.String("tracker", envOr("WL_TRACKER", "http://localhost:8080"), "Tracker base URL (or set WL_TRACKER env)")
		output := getCmd.String("output", "", "Output directory (default: current directory)")
		userID := getCmd.String("user-id", envOr("WL_USER_ID", ""), "User ID for passkey auth (or set WL_USER_ID env)")
		secret := getCmd.String("secret", envOr("TRACKER_SECRET", ""), "Tracker secret for passkey signing (or set TRACKER_SECRET env)")
		seed := getCmd.Bool("seed", false, "Keep seeding after the download until interrupted")
		getCmd.Parse(os.Args[2:])

		magnetURI := getCmd.Arg(0)
		if magnetURI == "" {
			log.Fatal("Magnet link is required: wl get [--tracker URL] <magnet-link>")
		}

		opts := getOpts{
			magnetURI:  magnetURI,
			trackerURL: *tracker,
			outputDir:  *output,
			userID:     *userID,
			secret:     *secret,
			seed:       *seed,
		}
		if err := runGet(opts); err != nil {
			log.Fatal(err)
		}
	case "seed":
		seedCmd := flag.NewFlagSet("seed", flag.ExitOnError)
		tracker := seedCmd.String("tracker", envOr("WL_TRACKER", "http://localhost:8080"), "Tracker base URL, used if the torrent names none (or set WL_TRACKER env)")
		userID := seedCmd.String("user-id", envOr("WL_USER_ID", ""), "User ID for passkey auth (or set WL_USER_ID env)")
		secret := seedCmd.String("secret", envOr("TRACKER_SECRET", ""), "Tracker secret for passkey signing (or set TRACKER_SECRET env)")
		seedCmd.Parse(os.Args[2:])

		if seedCmd.NArg() != 2 {
			log.Fatal("Usage: wl seed [--tracker URL] <torrent-file> <data-path>")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := runSeed(ctx, seedOpts{
			torrentFile: seedCmd.Arg(0),
			dataPath:    seedCmd.Arg(1),
			trackerURL:  *tracker,
			userID:      *userID,
			secret:      *secret,
		}); err != nil {
			log.Fatal(err)
		}
	case "keygen", "publish", "mirror", "pull":
		if err := runHubCommand(os.Args[1], os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}

type createOpts struct {
	path        string
	stream      string
	name        string
	trackerURL  string
	pieceLen    int
	apiKey      string
	userID      string
	secret      string
	private     bool
	description string
	publisher   string
	license     string
	category    string
	tags        string
	comment     string
	webseeds    []string
}

// stringSlice is a repeatable string flag (e.g. --webseed a --webseed b).
type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func runCreate(opts createOpts) error {
	// The torrent is uploaded and shared, so it never carries the passkey;
	// wl seed and wl get add it when they announce.
	announceURL := buildAnnounceURL(opts.trackerURL, "", "")

	var result *torrent.CreateResult
	var totalSize int64
	var err error
	if opts.stream != "" {
		result, totalSize, opts.name, err = createFromStream(opts, announceURL)
	} else {
		result, totalSize, opts.name, err = createFromPath(opts, announceURL)
	}
	if err != nil {
		return err
	}

	// Write .torrent file
	outFile := opts.name + ".torrent"
	if err := os.WriteFile(outFile, result.TorrentBytes, 0644); err != nil {
		return fmt.Errorf("write torrent file: %w", err)
	}

	// Register with weightless. Registry is ALWAYS at /api/registry relative
	// to the tracker root.
	registryURL := trackerRoot(opts.trackerURL) + "/api/registry"

	regBody := registryBody{
		InfoHash:    result.InfoHashHex,
		V1InfoHash:  result.InfoHashV1Hex,
		Name:        opts.name,
		Size:        totalSize,
		Description: opts.description,
		Publisher:   opts.publisher,
		License:     opts.license,
		Category:    opts.category,
		Tags:        opts.tags,
		TorrentData: result.TorrentBytes,
	}
	if err := registerHash(registryURL, regBody, opts.apiKey); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: registry offline (%v). Torrent file is still valid.\n", err)
	} else {
		fmt.Printf("Registered with %s\n", registryURL)
	}

	fmt.Printf("\nTorrent: %s\n", outFile)
	fmt.Printf("Hash:    %s\n", result.InfoHashHex)
	fmt.Printf("Magnet:  %s\n", result.MagnetLink)
	return nil
}

// createFromPath builds a torrent from a local file or directory.
// Returns the result, total size, and resolved name.
func createFromPath(opts createOpts, announceURL string) (*torrent.CreateResult, int64, string, error) {
	absPath, err := filepath.Abs(opts.path)
	if err != nil {
		return nil, 0, "", fmt.Errorf("resolve path: %w", err)
	}
	name := opts.name
	if name == "" {
		name = filepath.Base(absPath)
	}

	fmt.Printf("Creating torrent for %s...\n", absPath)
	result, err := torrent.Create(torrent.CreateOptions{
		Path:        absPath,
		Name:        name,
		PieceLength: opts.pieceLen,
		AnnounceURL: announceURL,
		Private:     opts.private,
		Comment:     opts.comment,
		Source:      envOr("WL_SOURCE", ""),
		CreatedBy:   envOr("WL_CREATED_BY", ""),
		WebSeeds:    opts.webseeds,
	})
	if err != nil {
		return nil, 0, "", fmt.Errorf("create torrent: %w", err)
	}

	var totalSize int64
	if info, err := os.Stat(absPath); err == nil {
		if info.IsDir() {
			filepath.Walk(absPath, func(_ string, fi os.FileInfo, _ error) error {
				switch {
				case fi == nil:
				case fi.IsDir() && torrent.Excluded(fi.Name()):
					return filepath.SkipDir
				case !fi.IsDir() && !torrent.Excluded(fi.Name()):
					totalSize += fi.Size()
				}
				return nil
			})
		} else {
			totalSize = info.Size()
		}
	}
	return result, totalSize, name, nil
}

// createFromStream torrentifies a remote HTTP origin without downloading it to
// disk: it streams the body once to hash it, and carries the origin URL as a
// web seed so clients can fetch from it. Requires a known Content-Length.
func createFromStream(opts createOpts, announceURL string) (*torrent.CreateResult, int64, string, error) {
	streamURL := opts.stream
	u, err := url.Parse(streamURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, 0, "", fmt.Errorf("--stream must be an http(s) URL, got %q", streamURL)
	}
	name := opts.name
	if name == "" {
		name = path.Base(u.Path)
	}
	if name == "" || name == "." || name == "/" {
		return nil, 0, "", fmt.Errorf("could not derive a name from %q; pass --name", streamURL)
	}

	fmt.Printf("Streaming and hashing %s...\n", streamURL)
	resp, err := http.Get(streamURL)
	if err != nil {
		return nil, 0, "", fmt.Errorf("fetch stream: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, "", fmt.Errorf("stream origin returned status %d", resp.StatusCode)
	}
	if resp.ContentLength <= 0 {
		return nil, 0, "", fmt.Errorf("stream origin did not report a Content-Length; cannot hash without a known size")
	}

	// The origin is itself a web seed; add it (deduped) to any explicit ones.
	webseeds := append([]string{streamURL}, opts.webseeds...)

	result, err := torrent.CreateStream(torrent.CreateOptions{
		Name:        name,
		PieceLength: opts.pieceLen,
		AnnounceURL: announceURL,
		Private:     opts.private,
		Comment:     opts.comment,
		Source:      envOr("WL_SOURCE", ""),
		CreatedBy:   envOr("WL_CREATED_BY", ""),
		WebSeeds:    webseeds,
	}, resp.Body, resp.ContentLength, name)
	if err != nil {
		return nil, 0, "", fmt.Errorf("create torrent from stream: %w", err)
	}
	return result, resp.ContentLength, name, nil
}

type registryBody struct {
	InfoHash    string `json:"info_hash"`
	V1InfoHash  string `json:"v1_info_hash,omitempty"`
	Name        string `json:"name"`
	Size        int64  `json:"size,omitempty"`
	Description string `json:"description,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
	License     string `json:"license,omitempty"`
	Category    string `json:"category,omitempty"`
	Tags        string `json:"tags,omitempty"`
	TorrentData []byte `json:"torrent_data,omitempty"`
}

// sanitizeFilename returns name if it is safe to use as a bare filename,
// otherwise fallback. It rejects (rather than reinterprets) any path
// separator, NUL, or "."/".." component, since a magnet's dn parameter is
// attacker-controlled and must not influence where a file is written.
func sanitizeFilename(name, fallback string) string {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return fallback
	}
	return name
}

type getOpts struct {
	magnetURI  string
	trackerURL string
	outputDir  string
	owner      string // see client.DownloadOptions.Owner
	userID     string
	secret     string
	seed       bool
}

func runGet(opts getOpts) error {
	mag, err := torrent.ParseMagnet(opts.magnetURI)
	if err != nil {
		return fmt.Errorf("parse magnet: %w", err)
	}
	params, err := url.ParseQuery(strings.TrimPrefix(opts.magnetURI, "magnet:?"))
	if err != nil {
		return fmt.Errorf("parse magnet query: %w", err)
	}

	hash := mag.BestHash()
	name := mag.DisplayName
	if name == "" {
		name = hash[:16]
	}

	fmt.Printf("Fetching metadata for %s...\n", name)
	if mag.InfoHashV1 != "" {
		fmt.Printf("  v1 hash: %s\n", mag.InfoHashV1)
	}
	if mag.InfoHashV2 != "" {
		fmt.Printf("  v2 hash: %s\n", mag.InfoHashV2)
	}

	trackerBase, announceURL := resolveTracker(mag.Trackers, opts.trackerURL, opts.userID, opts.secret)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Determine output directory
	outDir := opts.outputDir
	if outDir == "" {
		outDir = "."
	}

	return client.Download(ctx, client.DownloadOptions{
		Magnet: mag,
		// Metadata: try the registry first; Download falls back to BEP 9 peer
		// exchange, so a magnet resolves even without a registry entry.
		TorrentBytes: registryTorrent(trackerBase, mag),
		WebSeeds:     params["ws"],
		AnnounceURL:  announceURL,
		OutputDir:    outDir,
		Owner:        opts.owner,
		Seed:         opts.seed,
		OnMetadata: func(torrentBytes []byte, meta torrent.TorrentMeta) error {
			// The magnet's dn is attacker-controlled, so reject (rather than
			// reinterpret) anything that could escape outDir via filepath.Join
			// instead of naming the file.
			return saveTorrent(outDir, sanitizeFilename(name, hash[:16])+".torrent", torrentBytes, meta)
		},
	})
}

// resolveTracker picks the tracker to use: one the magnet or torrent names,
// else the --tracker flag. A passkey is a credential for the user's own tracker,
// so it is only added when a named tracker is that one, and the URL is then
// built from the flag, never from the magnet or torrent. Any other tracker gets
// the named URL as it stands.
func resolveTracker(named []string, trusted, userID, secret string) (trackerBase, announceURL string) {
	if len(named) == 0 || named[0] == "" {
		return trusted, buildAnnounceURL(trusted, userID, secret)
	}
	if userID != "" && secret != "" {
		for _, n := range named {
			if sameTracker(n, trusted) {
				return trackerRoot(trusted), buildAnnounceURL(trusted, userID, secret)
			}
		}
		fmt.Printf("  not sending your passkey to %s: it is not your tracker (--tracker %s)\n",
			trackerRoot(named[0]), trackerRoot(trusted))
	}
	return trackerRoot(named[0]), named[0]
}

// sameTracker reports whether two tracker URLs have the same scheme, host, port
// and root path.
func sameTracker(a, b string) bool {
	return canonicalTracker(a) == canonicalTracker(b)
}

func canonicalTracker(trackerURL string) string {
	u, err := url.Parse(trackerRoot(trackerURL))
	if err != nil {
		return trackerURL
	}
	host := strings.ToLower(u.Host)
	switch u.Scheme { // url.Parse lowercases the scheme
	case "http":
		host = strings.TrimSuffix(host, ":80")
	case "https":
		host = strings.TrimSuffix(host, ":443")
	}
	return u.Scheme + "://" + host + u.EscapedPath()
}

// saveTorrent writes the .torrent into outDir and prints what it holds. It
// writes through an os.Root rooted at outDir rather than os.WriteFile: a
// pre-existing symlink at the target path (planted by anything else sharing
// outDir) would otherwise make WriteFile follow it and overwrite a file outside
// outDir, since WriteFile does not distinguish "create" from "follow an
// existing symlink and truncate its target".
func saveTorrent(outDir, fileName string, torrentBytes []byte, meta torrent.TorrentMeta) error {
	outRoot, err := os.OpenRoot(outDir)
	if err != nil {
		return fmt.Errorf("open output directory %s: %w", outDir, err)
	}
	defer outRoot.Close()
	f, err := outRoot.OpenFile(fileName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("write torrent file: %w", err)
	}
	if _, err := f.Write(torrentBytes); err != nil {
		f.Close()
		return fmt.Errorf("write torrent file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write torrent file: %w", err)
	}

	// Print file listing
	fmt.Printf("\nTorrent: %s\n", filepath.Join(outDir, fileName))
	fmt.Printf("Pieces:  %d x %s\n", meta.PieceCount, formatBytes(int64(meta.PieceLength)))
	fmt.Printf("Total:   %s\n", formatBytes(meta.TotalSize))
	if files := meta.ContentFiles(); len(files) == 1 {
		fmt.Printf("File:    %s\n", files[0].Path)
	} else {
		fmt.Printf("Files:   %d\n", len(files))
		for _, f := range files {
			fmt.Printf("  %s  %s\n", formatBytes(f.Length), f.Path)
		}
	}
	return nil
}

// registryTorrent returns the registry's .torrent for the magnet, or nil if it
// has none that matches the magnet's hashes.
func registryTorrent(trackerBase string, mag torrent.Magnet) []byte {
	if tb, err := fetchTorrent(trackerBase, mag.BestHash()); err == nil {
		if infoBytes, ierr := torrent.ExtractInfoBytes(tb); ierr == nil {
			if verr := torrent.VerifyInfoHash(infoBytes, mag); verr == nil {
				if _, perr := torrent.ParseInfo(infoBytes); perr == nil {
					return tb
				}
			} else {
				fmt.Printf("  registry metadata failed hash verification, ignoring: %v\n", verr)
			}
		}
	}

	fmt.Println("  registry has no entry; fetching metadata from peers (BEP 9)...")
	return nil
}

type seedOpts struct {
	torrentFile string
	dataPath    string
	trackerURL  string
	userID      string
	secret      string
}

func runSeed(ctx context.Context, opts seedOpts) error {
	torrentBytes, err := os.ReadFile(opts.torrentFile)
	if err != nil {
		return fmt.Errorf("read torrent file: %w", err)
	}
	announce, err := torrentAnnounce(torrentBytes)
	if err != nil {
		return err
	}
	_, announceURL := resolveTracker([]string{announce}, opts.trackerURL, opts.userID, opts.secret)
	return client.Seed(ctx, client.SeedOptions{
		TorrentBytes: torrentBytes,
		DataPath:     opts.dataPath,
		AnnounceURL:  announceURL,
	})
}

// torrentAnnounce returns a .torrent's announce URL, or "" if it has none.
func torrentAnnounce(torrentBytes []byte) (string, error) {
	if err := wbencode.Validate(torrentBytes, wbencode.TorrentLimits); err != nil {
		return "", fmt.Errorf("torrent validate: %w", err)
	}
	var metainfo struct {
		Announce string `bencode:"announce"`
	}
	if err := bencode.DecodeBytes(torrentBytes, &metainfo); err != nil {
		return "", fmt.Errorf("decode torrent: %w", err)
	}
	return metainfo.Announce, nil
}

// trackerRoot strips a trailing "/announce" path segment (and anything after
// it, such as an existing passkey) plus any trailing slash from a tracker
// URL, returning the bare root that /announce and /api/registry are both
// built from. Accepts either a bare root or a full announce URL (e.g. one
// copied verbatim from a magnet's tr param), so callers can't double up
// "/announce". Operates on the parsed path only, so a hostname that merely
// contains "announce" (e.g. announce.example.org) is left untouched.
func trackerRoot(trackerURL string) string {
	u, err := url.Parse(trackerURL)
	if err != nil {
		return strings.TrimSuffix(trackerURL, "/")
	}
	segments := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	for i, seg := range segments {
		if seg == "announce" {
			u.Path = "/" + strings.Join(segments[:i], "/")
			break
		}
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimSuffix(u.String(), "/")
}

// buildAnnounceURL constructs the announce URL, optionally with a signed passkey path.
func buildAnnounceURL(trackerBase, userID, secret string) string {
	base := trackerRoot(trackerBase)
	if userID != "" && secret != "" {
		passkey := userID + "." + signUserID(userID, secret)
		return base + "/announce/" + passkey
	}
	return base + "/announce"
}

// signUserID generates an HMAC-SHA256 signature matching the tracker's auth.
func signUserID(userID, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(userID))
	return hex.EncodeToString(mac.Sum(nil))
}

// fetchTorrent downloads the .torrent binary from the tracker registry API.
func fetchTorrent(trackerBase, infoHash string) ([]byte, error) {
	u := trackerRoot(trackerBase) + "/api/registry/torrent?info_hash=" + url.QueryEscape(infoHash)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("torrent not found in registry (hash: %s)", infoHash)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry returned %d", resp.StatusCode)
	}

	return io.ReadAll(resp.Body)
}

func formatBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func registerHash(registryURL string, body registryBody, apiKey string) error {
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", registryURL, bytes.NewReader(jsonBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-Weightless-Key", apiKey)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("registry returned %d", resp.StatusCode)
	}
	return nil
}
