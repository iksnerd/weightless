package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	abencode "github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/zeebo/bencode"
	"weightless/internal/client"
	"weightless/internal/torrent"
)

// --- Helpers ---

// testFile creates a temp file with the given content and returns its path.
func testFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// testDir creates a temp directory with multiple files and returns its path.
func testDir(t *testing.T, name string, files map[string][]byte) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	os.MkdirAll(dir, 0755)
	for fname, content := range files {
		sub := filepath.Join(dir, filepath.Dir(fname))
		os.MkdirAll(sub, 0755)
		os.WriteFile(filepath.Join(dir, fname), content, 0644)
	}
	return dir
}

// registryServer returns a test server that captures the registration body.
func registryServer(t *testing.T, received *registryBody) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if received != nil {
			json.NewDecoder(r.Body).Decode(received)
		}
		w.WriteHeader(http.StatusCreated)
	}))
}

// runInDir runs runCreate and cleans up the output torrent file.
func runInDir(t *testing.T, opts createOpts) error {
	t.Helper()
	dir := t.TempDir()
	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	err := runCreate(opts)

	// Clean up any generated torrent files
	matches, _ := filepath.Glob(filepath.Join(dir, "*.torrent"))
	for _, m := range matches {
		os.Remove(m)
	}
	return err
}

// readTorrent runs runCreate in a temp dir and returns the parsed torrent metadata.
func readTorrent(t *testing.T, opts createOpts) (meta map[string]interface{}, info map[string]interface{}) {
	t.Helper()
	dir := t.TempDir()
	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	if err := runCreate(opts); err != nil {
		t.Fatalf("runCreate failed: %v", err)
	}

	matches, _ := filepath.Glob(filepath.Join(dir, "*.torrent"))
	if len(matches) == 0 {
		t.Fatal("no torrent file created")
	}

	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	bencode.DecodeBytes(data, &meta)
	if i, ok := meta["info"]; ok {
		info = i.(map[string]interface{})
	}
	return
}

// --- envOr ---

func TestEnvOrFallback(t *testing.T) {
	os.Unsetenv("WL_TEST_ENVOR")
	if got := envOr("WL_TEST_ENVOR", "default"); got != "default" {
		t.Errorf("expected 'default', got %q", got)
	}
}

func TestEnvOrOverride(t *testing.T) {
	t.Setenv("WL_TEST_ENVOR", "custom")
	if got := envOr("WL_TEST_ENVOR", "default"); got != "custom" {
		t.Errorf("expected 'custom', got %q", got)
	}
}

// --- Torrent creation ---

func TestCreateSingleFile(t *testing.T) {
	path := testFile(t, "test.dat", []byte("hello world data"))
	server := registryServer(t, nil)
	defer server.Close()

	err := runInDir(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL, pieceLen: torrent.MinPieceLength,
	})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
}

func TestCreateDirectory(t *testing.T) {
	dir := testDir(t, "dataset", map[string][]byte{
		"a.txt":        []byte("hello"),
		"b.txt":        []byte("world"),
		"nested/c.txt": []byte("deep"),
	})
	server := registryServer(t, nil)
	defer server.Close()

	err := runInDir(t, createOpts{
		path: dir, trackerURL: server.URL,
	})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
}

func TestCreateBadPath(t *testing.T) {
	err := runCreate(createOpts{
		path: "/nonexistent/path", trackerURL: "http://localhost:8080",
	})
	if err == nil {
		t.Error("expected error for nonexistent path")
	}
}

func TestCreateDefaultName(t *testing.T) {
	path := testFile(t, "mydata.bin", []byte("content"))
	server := registryServer(t, nil)
	defer server.Close()

	meta, _ := readTorrent(t, createOpts{
		path: path, trackerURL: server.URL, pieceLen: torrent.MinPieceLength,
	})
	// Name should default to basename
	if meta["announce"] == nil {
		t.Error("missing announce in torrent")
	}
}

// --- Torrent output verification ---

func TestOutputHasV1AndV2Fields(t *testing.T) {
	path := testFile(t, "test.dat", make([]byte, 64*1024))
	server := registryServer(t, nil)
	defer server.Close()

	_, info := readTorrent(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL, pieceLen: torrent.MinPieceLength,
	})
	// v2
	if v, _ := info["meta version"].(int64); v != 2 {
		t.Errorf("expected meta version 2, got %v", info["meta version"])
	}
	if info["file tree"] == nil {
		t.Error("missing file tree (v2)")
	}
	// v1
	if info["pieces"] == nil {
		t.Error("missing pieces (v1)")
	}
}

func TestOutputPrivateFlag(t *testing.T) {
	path := testFile(t, "test.dat", []byte("private"))
	server := registryServer(t, nil)
	defer server.Close()

	_, info := readTorrent(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL,
		pieceLen: torrent.MinPieceLength, private: true,
	})
	if v, _ := info["private"].(int64); v != 1 {
		t.Errorf("expected private=1, got %v", info["private"])
	}
}

func TestOutputNotPrivateByDefault(t *testing.T) {
	path := testFile(t, "test.dat", []byte("open"))
	server := registryServer(t, nil)
	defer server.Close()

	_, info := readTorrent(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL, pieceLen: torrent.MinPieceLength,
	})
	if _, ok := info["private"]; ok {
		t.Error("torrent should not have private field by default")
	}
}

func TestOutputBranding(t *testing.T) {
	path := testFile(t, "test.dat", []byte("brand"))
	server := registryServer(t, nil)
	defer server.Close()

	t.Setenv("WL_SOURCE", "my-tracker.example.com")
	t.Setenv("WL_CREATED_BY", "TestCLI v1")

	meta, info := readTorrent(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL, pieceLen: torrent.MinPieceLength,
	})
	if meta["created by"] != "TestCLI v1" {
		t.Errorf("expected 'TestCLI v1', got %v", meta["created by"])
	}
	if info["source"] != "my-tracker.example.com" {
		t.Errorf("expected source 'my-tracker.example.com', got %v", info["source"])
	}
}

func TestOutputNoBrandingByDefault(t *testing.T) {
	path := testFile(t, "test.dat", []byte("no brand"))
	server := registryServer(t, nil)
	defer server.Close()

	os.Unsetenv("WL_SOURCE")
	os.Unsetenv("WL_CREATED_BY")

	meta, info := readTorrent(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL, pieceLen: torrent.MinPieceLength,
	})
	if _, ok := meta["created by"]; ok {
		t.Error("should not have 'created by' when WL_CREATED_BY is unset")
	}
	if _, ok := info["source"]; ok {
		t.Error("should not have 'source' when WL_SOURCE is unset")
	}
}

// --- Magnet link ---

func TestMagnetLinkFormat(t *testing.T) {
	path := testFile(t, "test.dat", []byte("magnet test"))
	result, _ := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "test.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})

	if !strings.Contains(result.MagnetLink, "xt=urn:btih:") {
		t.Errorf("magnet missing v1 hash: %s", result.MagnetLink)
	}
	if !strings.Contains(result.MagnetLink, "xt=urn:btmh:1220") {
		t.Errorf("magnet missing v2 hash: %s", result.MagnetLink)
	}
	if !strings.Contains(result.MagnetLink, "dn=test.dat") {
		t.Errorf("magnet missing display name: %s", result.MagnetLink)
	}
}

// --- Registry communication ---

func TestRegistrySendsJSON(t *testing.T) {
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	registerHash(server.URL, registryBody{
		InfoHash: "abc123", Name: "TestData", Size: 999,
	}, "")

	if received.InfoHash != "abc123" {
		t.Errorf("expected hash 'abc123', got %q", received.InfoHash)
	}
	if received.Size != 999 {
		t.Errorf("expected size 999, got %d", received.Size)
	}
}

func TestRegistrySendsMetadata(t *testing.T) {
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	registerHash(server.URL, registryBody{
		InfoHash: "abc", Name: "Test", Description: "A test dataset",
		Publisher: "testlab", License: "MIT", Category: "models", Tags: "llm,weights",
	}, "")

	if received.Description != "A test dataset" {
		t.Errorf("expected description, got %q", received.Description)
	}
	if received.Tags != "llm,weights" {
		t.Errorf("expected tags 'llm,weights', got %q", received.Tags)
	}
}

func TestRegistrySendsAPIKey(t *testing.T) {
	var receivedKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedKey = r.Header.Get("X-Weightless-Key")
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	registerHash(server.URL, registryBody{InfoHash: "abc", Name: "Test"}, "my-key")
	if receivedKey != "my-key" {
		t.Errorf("expected key 'my-key', got %q", receivedKey)
	}
}

func TestRegistryNoKeyWhenEmpty(t *testing.T) {
	var receivedKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedKey = r.Header.Get("X-Weightless-Key")
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	registerHash(server.URL, registryBody{InfoHash: "abc", Name: "Test"}, "")
	if receivedKey != "" {
		t.Errorf("expected no key header, got %q", receivedKey)
	}
}

func TestRegistrySendsV1Hash(t *testing.T) {
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	registerHash(server.URL, registryBody{
		InfoHash: "v2hash", V1InfoHash: "v1hash", Name: "Hybrid",
	}, "")

	if received.V1InfoHash != "v1hash" {
		t.Errorf("expected v1 hash 'v1hash', got %q", received.V1InfoHash)
	}
}

// --- URL handling ---

func TestTrackerURLAppendAnnounce(t *testing.T) {
	// When tracker URL doesn't contain /announce, it should be appended
	path := testFile(t, "test.dat", []byte("url test"))
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	// server.URL is like http://127.0.0.1:PORT — no /announce
	err := runInDir(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL,
		pieceLen: torrent.MinPieceLength,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Registration should have been sent to server.URL + /api/registry
	if received.InfoHash == "" {
		t.Error("expected registration to occur")
	}
}

func TestTrackerURLWithAnnounce(t *testing.T) {
	// When tracker URL already contains /announce, registry URL should strip it
	path := testFile(t, "test.dat", []byte("url test"))
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	err := runInDir(t, createOpts{
		path: path, name: "test.dat", trackerURL: server.URL + "/announce",
		pieceLen: torrent.MinPieceLength,
	})
	if err != nil {
		t.Fatal(err)
	}
	if received.InfoHash == "" {
		t.Error("expected registration to occur")
	}
}

func TestTrackerRootHostnameContainingAnnounce(t *testing.T) {
	// A hostname that merely contains "announce" must not be truncated by a
	// naive substring search for "/announce".
	got := trackerRoot("https://announce.example.org/announce")
	want := "https://announce.example.org"
	if got != want {
		t.Errorf("trackerRoot(%q) = %q, want %q", "https://announce.example.org/announce", got, want)
	}
}

func TestRegisterBadURL(t *testing.T) {
	err := registerHash("://bad-url", registryBody{InfoHash: "abc", Name: "Test"}, "")
	if err == nil {
		t.Error("expected error for invalid URL")
	}
}

// --- Registry error handling ---

func TestRegistryServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	err := registerHash(server.URL, registryBody{InfoHash: "abc", Name: "Test"}, "")
	if err == nil {
		t.Error("expected error for 500 response")
	}
}

func TestRegistryServerDown(t *testing.T) {
	err := registerHash("http://127.0.0.1:1", registryBody{InfoHash: "abc", Name: "Test"}, "")
	if err == nil {
		t.Error("expected error for unreachable server")
	}
}

func TestCreateRegistryOffline(t *testing.T) {
	path := testFile(t, "data.bin", []byte("test"))

	err := runInDir(t, createOpts{
		path: path, name: "data.bin", trackerURL: "http://127.0.0.1:1",
		pieceLen: torrent.MinPieceLength,
	})
	if err != nil {
		t.Errorf("should succeed even if registry is offline: %v", err)
	}
}

// --- End-to-end: create + register ---

func TestEndToEndCreateAndRegister(t *testing.T) {
	path := testFile(t, "data.bin", []byte("end-to-end content"))
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	err := runInDir(t, createOpts{
		path: path, name: "data.bin", trackerURL: server.URL,
		pieceLen:    torrent.MinPieceLength,
		description: "E2E test", publisher: "tester", license: "MIT",
		category: "test", tags: "e2e,ci",
	})
	if err != nil {
		t.Fatalf("expected success: %v", err)
	}
	if received.InfoHash == "" {
		t.Error("expected registration to send info hash")
	}
	if received.V1InfoHash == "" {
		t.Error("expected registration to send v1 info hash")
	}
	if received.Description != "E2E test" {
		t.Errorf("expected description 'E2E test', got %q", received.Description)
	}
	if received.Size != 18 {
		t.Errorf("expected size 18, got %d", received.Size)
	}
	if received.TorrentData == nil {
		t.Error("expected torrent_data to be sent")
	}
}

// --- wl get ---

// torrentServer returns a test server that serves .torrent bytes on /api/registry/torrent and peer lists on /announce.
// An empty peerAddr gives an empty swarm.
func torrentServer(t *testing.T, torrentData []byte, peerAddr string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/registry/torrent" {
			if r.URL.Query().Get("info_hash") == "" {
				http.Error(w, "Missing info_hash", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Write(torrentData)
			return
		}
		if r.URL.Path == "/announce" {
			host, portStr, _ := net.SplitHostPort(peerAddr)
			port, _ := strconv.Atoi(portStr)
			ip := net.ParseIP(host).To4()

			peerBytes := make([]byte, 6)
			copy(peerBytes[0:4], ip)
			binary.BigEndian.PutUint16(peerBytes[4:6], uint16(port))

			if peerAddr == "" {
				peerBytes = nil
			}
			resp := map[string]interface{}{
				"interval": 1800,
				"peers":    string(peerBytes),
			}
			data, _ := bencode.EncodeBytes(resp)
			w.Write(data)
			return
		}
		// Also handle registry POST for create
		if r.URL.Path == "/api/registry" && r.Method == "POST" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		http.NotFound(w, r)
	}))
}

func TestGetParsesAndFetchesTorrent(t *testing.T) {
	// Create a real torrent first
	pieceData := make([]byte, torrent.MinPieceLength)
	copy(pieceData, "download this content")
	path := testFile(t, "getme.dat", pieceData)

	result, err := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "getme.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	peerAddr := startSeeder(t, result.TorrentBytes, path)
	server := torrentServer(t, result.TorrentBytes, peerAddr)
	defer server.Close()

	// Build magnet with the test server's URL
	magnet := "magnet:?xt=urn:btih:" + result.InfoHashV1Hex +
		"&xt=urn:btmh:1220" + result.InfoHashHex +
		"&dn=getme.dat&tr=" + server.URL + "/announce"

	outDir := t.TempDir()
	err = runGet(getOpts{
		magnetURI:  magnet,
		trackerURL: server.URL,
		outputDir:  outDir,
	})
	if err != nil {
		t.Fatalf("runGet failed: %v", err)
	}

	assertDownloaded(t, outDir, "getme.dat", pieceData)

	// Check .torrent file was saved
	saved := filepath.Join(outDir, "getme.dat.torrent")
	if _, err := os.Stat(saved); os.IsNotExist(err) {
		t.Error("expected .torrent file to be saved")
	}
}

func TestGetRejectsMismatchedRegistryMetadata(t *testing.T) {
	// The magnet names one torrent's hash...
	pieceData := make([]byte, torrent.MinPieceLength)
	copy(pieceData, "the real content")
	path := testFile(t, "real.dat", pieceData)
	real, err := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "real.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	// ...but the registry serves a different torrent's metadata under that
	// hash. Accepting it unverified would hand the downloader attacker-chosen
	// file paths, sizes, and piece hashes.
	otherData := make([]byte, torrent.MinPieceLength)
	copy(otherData, "malicious substituted content")
	otherPath := testFile(t, "evil.dat", otherData)
	malicious, err := torrent.Create(torrent.CreateOptions{
		Path: otherPath, Name: "evil.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Once the mismatched registry response is rejected, metadata fallback has
	// nothing to succeed with — runGet must fail rather than accept the
	// substitution.
	// The tracker names no usable peer, so nothing else can supply the metadata.
	server := torrentServer(t, malicious.TorrentBytes, "")
	defer server.Close()

	magnet := "magnet:?xt=urn:btih:" + real.InfoHashV1Hex +
		"&xt=urn:btmh:1220" + real.InfoHashHex +
		"&dn=real.dat&tr=" + server.URL + "/announce"

	outDir := t.TempDir()
	err = runGet(getOpts{
		magnetURI:  magnet,
		trackerURL: server.URL,
		outputDir:  outDir,
	})
	if err == nil {
		t.Fatal("expected runGet to fail when registry metadata does not match the magnet hash")
	}

	if _, statErr := os.Stat(filepath.Join(outDir, "evil.dat.torrent")); !os.IsNotExist(statErr) {
		t.Fatal("expected no torrent file to be written from unverified registry metadata")
	}
}

func TestGetRejectsPathTraversalDisplayName(t *testing.T) {
	pieceData := make([]byte, torrent.MinPieceLength)
	copy(pieceData, "escape attempt")
	path := testFile(t, "escape.dat", pieceData)

	result, err := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "escape.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	peerAddr := startSeeder(t, result.TorrentBytes, path)
	server := torrentServer(t, result.TorrentBytes, peerAddr)
	defer server.Close()

	// dn tries to write outside outDir via a parent-directory reference.
	magnet := "magnet:?xt=urn:btih:" + result.InfoHashV1Hex +
		"&xt=urn:btmh:1220" + result.InfoHashHex +
		"&dn=../escaped&tr=" + server.URL + "/announce"

	parent := t.TempDir()
	outDir := filepath.Join(parent, "out")
	if err := os.Mkdir(outDir, 0755); err != nil {
		t.Fatal(err)
	}

	err = runGet(getOpts{
		magnetURI:  magnet,
		trackerURL: server.URL,
		outputDir:  outDir,
	})
	if err != nil {
		t.Fatalf("runGet failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(parent, "escaped.torrent")); !os.IsNotExist(err) {
		t.Fatalf("expected no file to be written outside outDir, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "escaped.torrent")); !os.IsNotExist(err) {
		t.Fatalf("expected the traversal name to be rejected, not just contained, got err=%v", err)
	}
}

func TestGetUsesTrackerFromMagnet(t *testing.T) {
	// Create a torrent
	pieceData := make([]byte, torrent.MinPieceLength)
	copy(pieceData, "tracker from magnet")
	path := testFile(t, "test.dat", pieceData)

	result, err := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "test.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://placeholder/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	peerAddr := startSeeder(t, result.TorrentBytes, path)

	// Server that actually serves the torrent
	var requestedHash string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/registry/torrent" {
			requestedHash = r.URL.Query().Get("info_hash")
			w.Write(result.TorrentBytes)
			return
		}
		if r.URL.Path == "/announce" {
			host, portStr, _ := net.SplitHostPort(peerAddr)
			port, _ := strconv.Atoi(portStr)
			ip := net.ParseIP(host).To4()

			peerBytes := make([]byte, 6)
			copy(peerBytes[0:4], ip)
			binary.BigEndian.PutUint16(peerBytes[4:6], uint16(port))

			resp := map[string]interface{}{
				"interval": 1800,
				"peers":    string(peerBytes),
			}
			data, _ := bencode.EncodeBytes(resp)
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	// Build magnet with the server's announce URL
	magnet := "magnet:?xt=urn:btih:" + result.InfoHashV1Hex + "&dn=test.dat&tr=" + server.URL + "/announce"

	outDir := t.TempDir()
	err = runGet(getOpts{
		magnetURI:  magnet,
		trackerURL: "http://should-not-be-used:9999",
		outputDir:  outDir,
	})
	if err != nil {
		t.Fatalf("runGet failed: %v", err)
	}
	if requestedHash == "" {
		t.Error("expected tracker from magnet to be used")
	}
}

func TestGetPreservesMagnetPasskey(t *testing.T) {
	// A magnet's tr= param can already carry a signed passkey
	// (/announce/user.sig). With no --user-id/--secret override, that
	// passkey must reach the tracker unchanged, not get stripped down to a
	// bare /announce.
	pieceData := make([]byte, torrent.MinPieceLength)
	copy(pieceData, "preserve passkey")
	path := testFile(t, "test.dat", pieceData)

	result, err := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "test.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://placeholder/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	peerAddr := startSeeder(t, result.TorrentBytes, path)
	passkeyPath := "/announce/alice." + strings.Repeat("a", 64)

	var announcedPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/registry/torrent" {
			w.Write(result.TorrentBytes)
			return
		}
		if r.URL.Path == passkeyPath {
			announcedPath = r.URL.Path
			host, portStr, _ := net.SplitHostPort(peerAddr)
			port, _ := strconv.Atoi(portStr)
			ip := net.ParseIP(host).To4()

			peerBytes := make([]byte, 6)
			copy(peerBytes[0:4], ip)
			binary.BigEndian.PutUint16(peerBytes[4:6], uint16(port))

			resp := map[string]interface{}{
				"interval": 1800,
				"peers":    string(peerBytes),
			}
			data, _ := bencode.EncodeBytes(resp)
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	magnet := "magnet:?xt=urn:btih:" + result.InfoHashV1Hex + "&dn=test.dat&tr=" + server.URL + passkeyPath

	outDir := t.TempDir()
	err = runGet(getOpts{
		magnetURI: magnet,
		outputDir: outDir,
	})
	if err != nil {
		t.Fatalf("runGet failed: %v", err)
	}
	if announcedPath != passkeyPath {
		t.Errorf("announced path = %q, want %q (magnet's passkey should be preserved)", announcedPath, passkeyPath)
	}
}

func TestGetTrackerNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()

	err := runGet(getOpts{
		magnetURI:  "magnet:?xt=urn:btih:deadbeefdeadbeefdeadbeefdeadbeefdeadbeef&dn=missing",
		trackerURL: server.URL,
	})
	// Registry 404 → BEP 9 fallback → announce also 404s → clean failure.
	if err == nil {
		t.Fatal("expected error when neither registry nor peers can provide metadata")
	}
	if !strings.Contains(err.Error(), "peers") && !strings.Contains(err.Error(), "404") {
		t.Errorf("expected a metadata-acquisition error, got: %v", err)
	}
}

func TestGetTrackerDown(t *testing.T) {
	err := runGet(getOpts{
		magnetURI:  "magnet:?xt=urn:btih:deadbeefdeadbeefdeadbeefdeadbeefdeadbeef&dn=unreachable",
		trackerURL: "http://127.0.0.1:1",
	})
	if err == nil {
		t.Error("expected error for unreachable tracker")
	}
}

func TestGetBadMagnet(t *testing.T) {
	err := runGet(getOpts{
		magnetURI:  "not-a-magnet-link",
		trackerURL: "http://localhost:8080",
	})
	if err == nil {
		t.Error("expected error for invalid magnet")
	}
}

func TestGetDirectoryTorrent(t *testing.T) {
	dir := testDir(t, "dataset", map[string][]byte{
		"a.txt": []byte("aaaa"),
		"b.txt": []byte("bbbb"),
	})
	info := metainfo.Info{PieceLength: torrent.MinPieceLength}
	layers, err := info.BuildHybridFromFilePath(dir)
	if err != nil {
		t.Fatal(err)
	}
	infoBytes, err := abencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes, PieceLayers: layers}
	var torrentBytes bytes.Buffer
	if err := mi.Write(&torrentBytes); err != nil {
		t.Fatal(err)
	}

	peerAddr := startSeeder(t, torrentBytes.Bytes(), dir)
	server := torrentServer(t, torrentBytes.Bytes(), peerAddr)
	defer server.Close()

	// Build magnet with the test server's URL
	magnet := "magnet:?xt=urn:btih:" + mi.HashInfoBytes().HexString() +
		"&dn=dataset&tr=" + server.URL + "/announce"

	outDir := t.TempDir()
	err = runGet(getOpts{
		magnetURI:  magnet,
		trackerURL: server.URL,
		outputDir:  outDir,
	})
	if err != nil {
		t.Fatalf("runGet failed: %v", err)
	}
	assertDownloaded(t, outDir, "a.txt", []byte("aaaa"))
	assertDownloaded(t, outDir, "b.txt", []byte("bbbb"))
}

func TestParseTorrentMeta(t *testing.T) {
	path := testFile(t, "meta.dat", make([]byte, 32*1024))
	result, err := torrent.Create(torrent.CreateOptions{
		Path: path, Name: "meta.dat", PieceLength: torrent.MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})
	if err != nil {
		t.Fatal(err)
	}

	meta, err := torrent.Parse(result.TorrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "meta.dat" {
		t.Errorf("name = %q, want meta.dat", meta.Name)
	}
	if meta.TotalSize != 32*1024 {
		t.Errorf("size = %d, want %d", meta.TotalSize, 32*1024)
	}
	if meta.PieceCount == 0 {
		t.Error("expected non-zero piece count")
	}
	if len(meta.Files) != 1 {
		t.Errorf("expected 1 file, got %d", len(meta.Files))
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		name  string
		input int64
		want  string
	}{
		{"bytes", 500, "500 B"},
		{"exact_KB", 1024, "1.0 KB"},
		{"fractional_KB", 1536, "1.5 KB"},
		{"exact_MB", 1048576, "1.0 MB"},
		{"exact_GB", 1073741824, "1.0 GB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatBytes(tt.input)
			if got != tt.want {
				t.Errorf("formatBytes(%d) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// startSeeder serves dataPath with `wl seed`'s engine and returns the peer's
// address, learnt from its announce.
func startSeeder(t *testing.T, torrentBytes []byte, dataPath string) string {
	t.Helper()
	ports := make(chan string, 1)
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("event") == client.EventStarted {
			ports <- r.URL.Query().Get("port")
		}
		w.Write([]byte("d8:intervali1800e5:peers0:e"))
	}))
	t.Cleanup(tracker.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var seedErr error
	go func() {
		defer close(done)
		seedErr = client.Seed(ctx, client.SeedOptions{TorrentBytes: torrentBytes, DataPath: dataPath, AnnounceURL: tracker.URL + "/announce"})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if seedErr != nil {
			t.Errorf("Seed: %v", seedErr)
		}
	})
	select {
	case port := <-ports:
		return net.JoinHostPort("127.0.0.1", port)
	case <-done:
		t.Fatalf("Seed: %v", seedErr)
	case <-time.After(20 * time.Second):
		t.Fatal("seeder never announced")
	}
	return ""
}

// assertDownloaded fails unless dir holds name with the given content.
func assertDownloaded(t *testing.T, dir, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: downloaded content differs", name)
	}
}

// --- Passkey handling ---

func TestResolveTrackerSignsOnlyForTheConfiguredTracker(t *testing.T) {
	const mine = "https://tracker.example"
	signed := buildAnnounceURL(mine, "alice", "s3cret")

	tests := []struct {
		name  string
		named []string
		want  string
	}{
		{"no named tracker", nil, signed},
		{"same tracker", []string{mine + "/announce"}, signed},
		{"same tracker, default port and case", []string{"HTTPS://Tracker.Example:443/announce"}, signed},
		{"same tracker, someone else's passkey", []string{mine + "/announce/web.abc"}, signed},
		{"ours listed second", []string{"https://evil.example/announce", mine + "/announce"}, signed},
		{"other host", []string{"https://evil.example/announce"}, "https://evil.example/announce"},
		{"cleartext downgrade", []string{"http://tracker.example/announce"}, "http://tracker.example/announce"},
		{"other port", []string{mine + ":8443/announce"}, mine + ":8443/announce"},
		{"other path", []string{mine + "/t2/announce"}, mine + "/t2/announce"},
		{"lookalike userinfo", []string{"https://tracker.example@evil.example/announce"}, "https://tracker.example@evil.example/announce"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, got := resolveTracker(tt.named, mine, "alice", "s3cret"); got != tt.want {
				t.Errorf("announce URL = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCreateNeverWritesThePasskey(t *testing.T) {
	var received registryBody
	server := registryServer(t, &received)
	defer server.Close()

	dir := t.TempDir()
	t.Chdir(dir)
	err := runCreate(createOpts{
		path:       testFile(t, "model.bin", []byte("weights")),
		name:       "model.bin",
		trackerURL: server.URL,
		userID:     "alice",
		secret:     "s3cret",
	})
	if err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(filepath.Join(dir, "model.bin.torrent"))
	if err != nil {
		t.Fatal(err)
	}
	for where, data := range map[string][]byte{"the written torrent": written, "the registry upload": received.TorrentData} {
		announce, err := torrentAnnounce(data)
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		if announce != server.URL+"/announce" {
			t.Errorf("%s announces to %q, want %q", where, announce, server.URL+"/announce")
		}
	}
}
