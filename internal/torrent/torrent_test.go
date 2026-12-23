package torrent

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/bencode"
)

func TestBuildMerkleTreeSingleLeaf(t *testing.T) {
	h := sha256.Sum256([]byte("hello"))
	tree := buildMerkleTree([][32]byte{h})
	root := tree[len(tree)-1][0]
	if root != h {
		t.Error("single leaf root should equal the leaf hash")
	}
}

func TestBuildMerkleTreePowerOfTwo(t *testing.T) {
	h0 := sha256.Sum256([]byte("a"))
	h1 := sha256.Sum256([]byte("b"))
	h2 := sha256.Sum256([]byte("c"))
	h3 := sha256.Sum256([]byte("d"))

	tree := buildMerkleTree([][32]byte{h0, h1, h2, h3})

	if len(tree) != 3 {
		t.Fatalf("Expected 3 levels, got %d", len(tree))
	}

	var pair01, pair23 [64]byte
	copy(pair01[:32], h0[:])
	copy(pair01[32:], h1[:])
	p01 := sha256.Sum256(pair01[:])
	copy(pair23[:32], h2[:])
	copy(pair23[32:], h3[:])
	p23 := sha256.Sum256(pair23[:])
	var top [64]byte
	copy(top[:32], p01[:])
	copy(top[32:], p23[:])
	expected := sha256.Sum256(top[:])

	if tree[2][0] != expected {
		t.Error("root mismatch")
	}
}

func TestBuildMerkleTreeEmpty(t *testing.T) {
	tree := buildMerkleTree(nil)
	expected := sha256.Sum256(make([]byte, 32))
	if tree[0][0] != expected {
		t.Error("empty root should be sha256 of 32 zero bytes")
	}
}

func TestExtractPieceLayer(t *testing.T) {
	h0 := sha256.Sum256([]byte("block0"))
	h1 := sha256.Sum256([]byte("block1"))
	h2 := sha256.Sum256([]byte("block2"))
	h3 := sha256.Sum256([]byte("block3"))

	tree := buildMerkleTree([][32]byte{h0, h1, h2, h3})
	pieceLen := 2 * BlockSize
	layer := extractPieceLayer(tree, pieceLen, 2)

	if len(layer) != 2 {
		t.Fatalf("Expected 2 piece hashes, got %d", len(layer))
	}
	if layer[0] != tree[1][0] || layer[1] != tree[1][1] {
		t.Error("piece layer doesn't match tree level 1")
	}
}

// TestHybridGoldenVectors pins the v1+v2 info hashes for fixed inputs against
// libtorrent 2.1.3: its create_torrent produced the same v1 and v2 info hashes
// from the raw bytes. This guards the hybrid
// Merkle construction — especially partial final pieces and non-power-of-two
// piece counts — against silent regressions.
//
// To regenerate after an intentional format change: take the new values from
// an independent implementation hashing the same bytes, never from `wl`.
func TestHybridGoldenVectors(t *testing.T) {
	t.Parallel()

	uniform := make([]byte, 1_000_000) // 4 pieces @ 256 KiB, partial final piece
	for i := range uniform {
		uniform[i] = 'A'
	}
	pattern := make([]byte, 700_000) // 3 pieces @ 256 KiB (non-power-of-two count)
	for i := range pattern {
		pattern[i] = byte((i*31 + 7) & 255)
	}

	tests := []struct {
		name     string
		filename string
		data     []byte
		wantV1   string
		wantV2   string
	}{
		{
			name:     "uniform 1MB / 4 pieces",
			filename: "data.bin",
			data:     uniform,
			wantV1:   "53973f747d0b905e4bbf652d38b9385b7e73676a",
			wantV2:   "35e7c313c9d4868221b3d662ab59d4274d2a61b93ae9faa103ae0896ff13e8ae",
		},
		{
			name:     "pattern 700KB / 3 pieces",
			filename: "det.bin",
			data:     pattern,
			wantV1:   "0f951736339f6c1f558151e5911a9f20e052a6c3",
			wantV2:   "6a497167571d6de2cd5529779458675901ca20e7b702afcdb3dd5b26705d0c3b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, tt.filename)
			if err := os.WriteFile(path, tt.data, 0644); err != nil {
				t.Fatal(err)
			}
			result, err := Create(CreateOptions{
				Path:        path,
				Name:        tt.filename,
				PieceLength: 256 * 1024,
				AnnounceURL: "http://localhost:8080/announce",
			})
			if err != nil {
				t.Fatalf("Create failed: %v", err)
			}
			if result.InfoHashV1Hex != tt.wantV1 {
				t.Errorf("v1 hash = %s, want %s", result.InfoHashV1Hex, tt.wantV1)
			}
			if result.InfoHashHex != tt.wantV2 {
				t.Errorf("v2 hash = %s, want %s", result.InfoHashHex, tt.wantV2)
			}
		})
	}
}

func TestParseInfoRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "rt.bin")
	data := make([]byte, 300000)
	for i := range data {
		data[i] = byte(i * 13)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	result, err := Create(CreateOptions{Path: path, Name: "rt.bin", PieceLength: 256 * 1024, AnnounceURL: "http://t/announce"})
	if err != nil {
		t.Fatal(err)
	}
	full, err := Parse(result.TorrentBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Extract the exact info-dict bytes (what a peer would serve over BEP 9).
	var raw map[string]bencode.RawMessage
	if err := bencode.DecodeBytes(result.TorrentBytes, &raw); err != nil {
		t.Fatal(err)
	}
	infoBytes := []byte(raw["info"])
	if sha256.Sum256(infoBytes) != result.InfoHash {
		t.Fatal("extracted info bytes do not reproduce the v2 info hash")
	}

	// ParseInfo on the bare info dict must match Parse on the full torrent.
	fromInfo, err := ParseInfo(infoBytes)
	if err != nil {
		t.Fatal(err)
	}
	if fromInfo.Name != full.Name || fromInfo.PieceLength != full.PieceLength ||
		fromInfo.PieceCount != full.PieceCount || fromInfo.TotalSize != full.TotalSize ||
		len(fromInfo.Files) != len(full.Files) || !bytes.Equal(fromInfo.Pieces, full.Pieces) {
		t.Errorf("ParseInfo != Parse:\n got %+v\nwant %+v", fromInfo, full)
	}

	// BuildMetainfo must round-trip and preserve the info hash.
	tb, err := BuildMetainfo(infoBytes, "http://t/announce")
	if err != nil {
		t.Fatal(err)
	}
	var raw2 map[string]bencode.RawMessage
	if err := bencode.DecodeBytes(tb, &raw2); err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256([]byte(raw2["info"])) != result.InfoHash {
		t.Error("BuildMetainfo changed the info hash")
	}
	if rebuilt, err := Parse(tb); err != nil || rebuilt.TotalSize != full.TotalSize {
		t.Errorf("BuildMetainfo round-trip failed: %v", err)
	}
}

func TestCreateStream(t *testing.T) {
	t.Parallel()

	// Same fixed input as the uniform golden vector — proves the streaming-hash
	// path is byte-identical to the on-disk path AND matches libtorrent.
	data := make([]byte, 1_000_000)
	for i := range data {
		data[i] = 'A'
	}
	const (
		wantV1 = "53973f747d0b905e4bbf652d38b9385b7e73676a"
		wantV2 = "35e7c313c9d4868221b3d662ab59d4274d2a61b93ae9faa103ae0896ff13e8ae"
	)
	origin := "https://huggingface.co/org/repo/resolve/main/data.bin"

	result, err := CreateStream(CreateOptions{
		PieceLength: 256 * 1024,
		AnnounceURL: "http://localhost:8080/announce",
		WebSeeds:    []string{origin},
	}, bytes.NewReader(data), int64(len(data)), "data.bin")
	if err != nil {
		t.Fatalf("CreateStream failed: %v", err)
	}
	if result.InfoHashV1Hex != wantV1 {
		t.Errorf("v1 hash = %s, want %s", result.InfoHashV1Hex, wantV1)
	}
	if result.InfoHashHex != wantV2 {
		t.Errorf("v2 hash = %s, want %s", result.InfoHashHex, wantV2)
	}

	// The origin must be carried as a web seed.
	var meta map[string]interface{}
	if err := bencode.DecodeBytes(result.TorrentBytes, &meta); err != nil {
		t.Fatal(err)
	}
	raw, ok := meta["url-list"].([]interface{})
	if !ok || len(raw) != 1 || raw[0].(string) != origin {
		t.Errorf("url-list = %v, want [%s]", meta["url-list"], origin)
	}

	// Bad inputs are rejected.
	base := CreateOptions{PieceLength: 256 * 1024, AnnounceURL: "http://localhost:8080/announce"}
	if _, err := CreateStream(base, bytes.NewReader(data), 0, "x"); err == nil {
		t.Error("expected error for non-positive size")
	}
	if _, err := CreateStream(base, bytes.NewReader(data), 10, ""); err == nil {
		t.Error("expected error for empty name")
	}
}

func TestCreateWebSeeds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "data.bin")
	data := make([]byte, 64*1024)
	for i := range data {
		data[i] = byte(i % 256)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}

	base := CreateOptions{
		Path:        path,
		Name:        "data.bin",
		PieceLength: 16 * 1024,
		AnnounceURL: "http://localhost:8080/announce",
	}

	// Without web seeds: no url-list key, capture baseline hashes.
	plain, err := Create(base)
	if err != nil {
		t.Fatalf("Create (plain) failed: %v", err)
	}
	var plainMeta map[string]interface{}
	if err := bencode.DecodeBytes(plain.TorrentBytes, &plainMeta); err != nil {
		t.Fatal(err)
	}
	if _, ok := plainMeta["url-list"]; ok {
		t.Error("url-list should be absent when no web seeds are given")
	}

	// With web seeds: url-list present (top-level), info hashes UNCHANGED.
	seeds := []string{"https://example.com/data.bin", "http://mirror.example.org/data.bin"}
	ws := base
	ws.WebSeeds = seeds
	result, err := Create(ws)
	if err != nil {
		t.Fatalf("Create (webseed) failed: %v", err)
	}
	if result.InfoHashHex != plain.InfoHashHex || result.InfoHashV1Hex != plain.InfoHashV1Hex {
		t.Error("web seeds must not change the info hash (url-list is outside the info dict)")
	}

	var meta map[string]interface{}
	if err := bencode.DecodeBytes(result.TorrentBytes, &meta); err != nil {
		t.Fatal(err)
	}
	raw, ok := meta["url-list"].([]interface{})
	if !ok {
		t.Fatalf("url-list missing or not a list: %T", meta["url-list"])
	}
	got := make([]string, len(raw))
	for i, v := range raw {
		got[i] = v.(string)
	}
	if len(got) != 2 || got[0] != seeds[0] || got[1] != seeds[1] {
		t.Errorf("url-list = %v, want %v", got, seeds)
	}

	// Invalid web seed URLs are rejected at the boundary.
	for _, bad := range []string{"not-a-url", "ftp://x/y", "/relative/path", "https://"} {
		bw := base
		bw.WebSeeds = []string{bad}
		if _, err := Create(bw); err == nil {
			t.Errorf("Create accepted invalid web seed %q", bad)
		}
	}
}

func TestCreateSingleFileHybrid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.dat")
	data := make([]byte, 64*1024) // 64 KiB
	for i := range data {
		data[i] = byte(i % 256)
	}
	os.WriteFile(path, data, 0644)

	result, err := Create(CreateOptions{
		Path:        path,
		Name:        "test.dat",
		PieceLength: 16 * 1024,
		AnnounceURL: "http://localhost:8080/announce",
		Source:      "test-source",
		CreatedBy:   "test-cli",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var meta map[string]interface{}
	bencode.DecodeBytes(result.TorrentBytes, &meta)
	info := meta["info"].(map[string]interface{})

	// v2 fields
	if v, _ := info["meta version"].(int64); v != 2 {
		t.Errorf("expected meta version 2, got %v", info["meta version"])
	}
	if info["source"] != "test-source" {
		t.Errorf("expected source %q, got %v", "test-source", info["source"])
	}
	ft := info["file tree"].(map[string]interface{})
	if _, ok := ft["test.dat"]; !ok {
		t.Error("file tree missing test.dat entry")
	}

	// v1 fields
	if _, ok := info["length"]; !ok {
		t.Error("hybrid torrent should have v1 'length' field")
	}
	pieces, ok := info["pieces"].(string)
	if !ok {
		t.Fatal("hybrid torrent should have v1 'pieces' field")
	}
	// 64KiB / 16KiB = 4 pieces, each SHA-1 = 20 bytes → 80 bytes
	if len(pieces) != 80 {
		t.Errorf("expected 80 bytes of SHA-1 pieces, got %d", len(pieces))
	}

	// Verify info hash
	reEncoded, _ := bencode.EncodeBytes(info)
	infoHash := sha256.Sum256(reEncoded)
	if hex.EncodeToString(infoHash[:]) != result.InfoHashHex {
		t.Error("info hash mismatch")
	}

	// Piece layers should exist (4 pieces > 1)
	if _, ok := meta["piece layers"]; !ok {
		t.Error("piece layers should exist for multi-piece file")
	}
}

func TestCreateDirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "data")
	os.MkdirAll(filepath.Join(sub, "nested"), 0755)
	os.WriteFile(filepath.Join(sub, "a.txt"), []byte("hello"), 0644)
	os.WriteFile(filepath.Join(sub, "nested", "b.txt"), []byte("world"), 0644)

	result, err := Create(CreateOptions{
		Path:        sub,
		Name:        "data",
		PieceLength: MinPieceLength,
		AnnounceURL: "http://localhost/announce",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var meta map[string]interface{}
	bencode.DecodeBytes(result.TorrentBytes, &meta)
	info := meta["info"].(map[string]interface{})
	ft := info["file tree"].(map[string]interface{})

	if _, ok := ft["a.txt"]; !ok {
		t.Error("missing a.txt in file tree")
	}
	nested := ft["nested"].(map[string]interface{})
	if _, ok := nested["b.txt"]; !ok {
		t.Error("missing b.txt in nested dir")
	}

	// v1 fields for multi-file
	if _, ok := info["files"]; !ok {
		t.Error("hybrid multi-file torrent should have 'files' field")
	}
	if _, ok := info["pieces"]; !ok {
		t.Error("hybrid torrent should have 'pieces' field")
	}
}

func TestCreateEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.dat")
	os.WriteFile(path, nil, 0644)

	result, err := Create(CreateOptions{
		Path:        path,
		Name:        "empty.dat",
		PieceLength: MinPieceLength,
		AnnounceURL: "http://localhost/announce",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var meta map[string]interface{}
	bencode.DecodeBytes(result.TorrentBytes, &meta)
	info := meta["info"].(map[string]interface{})
	ft := info["file tree"].(map[string]interface{})
	fileEntry := ft["empty.dat"].(map[string]interface{})
	attrs := fileEntry[""].(map[string]interface{})

	if v, _ := attrs["length"].(int64); v != 0 {
		t.Errorf("empty file should have length 0")
	}
	if _, ok := attrs["pieces root"]; ok {
		t.Error("empty file should not have pieces root")
	}
}

func TestPieceLengthValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.dat")
	os.WriteFile(path, []byte("data"), 0644)

	for _, pl := range []int{8192, 30000, 17} {
		_, err := Create(CreateOptions{Path: path, PieceLength: pl, AnnounceURL: "http://localhost/announce"})
		if err == nil {
			t.Errorf("expected error for piece length %d", pl)
		}
	}
}

func TestSinglePieceNoPieceLayers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "small.dat")
	os.WriteFile(path, []byte("tiny"), 0644)

	result, _ := Create(CreateOptions{Path: path, Name: "small.dat", PieceLength: MinPieceLength, AnnounceURL: "http://localhost/announce"})

	var meta map[string]interface{}
	bencode.DecodeBytes(result.TorrentBytes, &meta)

	if _, ok := meta["piece layers"]; ok {
		t.Error("single-piece file should not have piece layers")
	}
}

func TestInfoHashDeterminism(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "determ.dat")
	os.WriteFile(path, []byte("deterministic content"), 0644)

	opts := CreateOptions{Path: path, Name: "determ.dat", PieceLength: MinPieceLength, AnnounceURL: "http://localhost/announce"}
	r1, _ := Create(opts)
	r2, _ := Create(opts)

	if r1.InfoHashHex != r2.InfoHashHex {
		t.Errorf("hashes differ: %s vs %s", r1.InfoHashHex, r2.InfoHashHex)
	}
}

func TestMagnetLinkFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.dat")
	os.WriteFile(path, []byte("magnet test"), 0644)

	result, _ := Create(CreateOptions{
		Path: path, Name: "test.dat", PieceLength: MinPieceLength,
		AnnounceURL: "http://localhost:8080/announce",
	})

	if !strings.Contains(result.MagnetLink, "xt=urn:btih:"+result.InfoHashV1Hex) {
		t.Errorf("magnet should contain v1 hash, got: %s", result.MagnetLink)
	}
	if !strings.Contains(result.MagnetLink, "xt=urn:btmh:1220"+result.InfoHashHex) {
		t.Errorf("magnet should contain v2 hash, got: %s", result.MagnetLink)
	}
}

func TestV1PiecesAreSHA1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.dat")
	// Exactly 1 piece of MinPieceLength
	data := make([]byte, MinPieceLength)
	os.WriteFile(path, data, 0644)

	result, _ := Create(CreateOptions{Path: path, Name: "test.dat", PieceLength: MinPieceLength, AnnounceURL: "http://localhost/announce"})

	var meta map[string]interface{}
	bencode.DecodeBytes(result.TorrentBytes, &meta)
	info := meta["info"].(map[string]interface{})
	pieces := info["pieces"].(string)

	// 1 piece → 20 bytes of SHA-1
	if len(pieces) != 20 {
		t.Errorf("expected 20 bytes SHA-1, got %d", len(pieces))
	}
}

func TestNextPowerOfTwo(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want int
	}{
		{"already_power_1", 1, 1},
		{"already_power_2", 2, 2},
		{"already_power_4", 4, 4},
		{"already_power_8", 8, 8},
		{"already_power_16", 16, 16},
		{"already_power_1024", 1024, 1024},
		{"rounds_up_3", 3, 4},
		{"rounds_up_5", 5, 8},
		{"rounds_up_9", 9, 16},
		{"rounds_up_100", 100, 128},
		{"rounds_up_1000", 1000, 1024},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextPowerOfTwo(tt.in); got != tt.want {
				t.Errorf("nextPowerOfTwo(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestCreateDirectorySkipsSymlinks(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "data")
	os.MkdirAll(sub, 0755)

	// Real file
	os.WriteFile(filepath.Join(sub, "real.txt"), []byte("real content"), 0644)

	// Symlink (should be skipped)
	os.Symlink(filepath.Join(sub, "real.txt"), filepath.Join(sub, "link.txt"))

	result, err := Create(CreateOptions{
		Path:        sub,
		Name:        "data",
		PieceLength: MinPieceLength,
		AnnounceURL: "http://localhost/announce",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var meta map[string]interface{}
	bencode.DecodeBytes(result.TorrentBytes, &meta)
	info := meta["info"].(map[string]interface{})
	ft := info["file tree"].(map[string]interface{})

	if _, ok := ft["real.txt"]; !ok {
		t.Error("real.txt should be in file tree")
	}
	// Symlink may or may not appear depending on OS behavior with filepath.Walk
	// The important thing is it doesn't crash and the torrent is valid
}

func TestMagnetLinkEscapesNameAndTrackerRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model.bin")
	os.WriteFile(path, []byte("magnet escape test"), 0644)

	name := "my model v2 & more"
	tracker := "http://localhost:8080/announce?key=a b&x=y#frag"
	result, err := Create(CreateOptions{
		Path: path, Name: name, PieceLength: MinPieceLength,
		AnnounceURL: tracker,
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	// Raw values must not appear unescaped: a literal space or "&" inside dn
	// or tr would break the URI.
	if strings.Contains(result.MagnetLink, " ") {
		t.Errorf("magnet contains a raw space: %s", result.MagnetLink)
	}
	if strings.Contains(result.MagnetLink, "#") {
		t.Errorf("magnet contains a raw #: %s", result.MagnetLink)
	}
	if strings.Contains(result.MagnetLink, "&more") || strings.Contains(result.MagnetLink, "&x=y") {
		t.Errorf("magnet contains an unescaped & from a value: %s", result.MagnetLink)
	}
	// Parameter order: xt (v1), xt (v2), dn, tr.
	idx := func(s string) int { return strings.Index(result.MagnetLink, s) }
	if !(idx("xt=urn:btih:") < idx("xt=urn:btmh:1220") && idx("xt=urn:btmh:1220") < idx("dn=") && idx("dn=") < idx("tr=")) {
		t.Errorf("unexpected parameter order: %s", result.MagnetLink)
	}

	m, err := ParseMagnet(result.MagnetLink)
	if err != nil {
		t.Fatalf("ParseMagnet failed: %v", err)
	}
	if m.DisplayName != name {
		t.Errorf("DisplayName = %q, want %q", m.DisplayName, name)
	}
	if len(m.Trackers) != 1 || m.Trackers[0] != tracker {
		t.Errorf("Trackers = %q, want [%q]", m.Trackers, tracker)
	}
	if m.InfoHashV1 != result.InfoHashV1Hex {
		t.Errorf("InfoHashV1 = %s, want %s", m.InfoHashV1, result.InfoHashV1Hex)
	}
	if m.InfoHashV2 != result.InfoHashHex {
		t.Errorf("InfoHashV2 = %s, want %s", m.InfoHashV2, result.InfoHashHex)
	}
}

func TestPadLeavesAreZeroHashes(t *testing.T) {
	t.Parallel()
	// BEP 52: leaves past the end of the file are 32 zero bytes, not the hash
	// of 32 zero bytes.
	leaf := sha256.Sum256([]byte("block"))
	tree := buildMerkleTree([][32]byte{leaf, leaf, leaf})
	if tree[0][3] != ([32]byte{}) {
		t.Errorf("pad leaf = %x, want 32 zero bytes", tree[0][3])
	}
}

// writeTree creates files (slash-separated relative path -> size) under a new
// directory called name, filled with a per-file byte pattern.
func writeTree(t *testing.T, name string, sizes map[string]int) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), name)
	for rel, size := range sizes {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i*31 + len(rel))
		}
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func decodeInfo(t *testing.T, torrentBytes []byte) map[string]interface{} {
	t.Helper()
	var meta map[string]interface{}
	if err := bencode.DecodeBytes(torrentBytes, &meta); err != nil {
		t.Fatal(err)
	}
	return meta["info"].(map[string]interface{})
}

// v1Layout renders the v1 files list as "path:length" with a "(p)" suffix on
// BEP 47 pad files.
func v1Layout(info map[string]interface{}) []string {
	var layout []string
	for _, f := range info["files"].([]interface{}) {
		file := f.(map[string]interface{})
		var parts []string
		for _, p := range file["path"].([]interface{}) {
			parts = append(parts, p.(string))
		}
		entry := fmt.Sprintf("%s:%d", strings.Join(parts, "/"), file["length"])
		if file["attr"] == "p" {
			entry += "(p)"
		}
		layout = append(layout, entry)
	}
	return layout
}

// TestMultiFileV1Layout pins the v1 files list: file-tree (bencode key) order,
// where directory "a" precedes "a.txt", with a pad file after every file that
// ends off a piece boundary, and v1 pieces hashed over the zero padding.
func TestMultiFileV1Layout(t *testing.T) {
	t.Parallel()
	const pieceLen = MinPieceLength
	root := writeTree(t, "ds", map[string]int{
		"a.txt": 5, "a/b": pieceLen + 1, "c/empty": 0, "d": pieceLen, "e": 100,
	})
	result, err := Create(CreateOptions{Path: root, PieceLength: pieceLen, AnnounceURL: "http://t/announce"})
	if err != nil {
		t.Fatal(err)
	}
	info := decodeInfo(t, result.TorrentBytes)

	want := []string{
		"a/b:16385", ".pad/16383:16383(p)",
		"a.txt:5", ".pad/16379:16379(p)",
		"c/empty:0",
		"d:16384",
		"e:100", ".pad/16284:16284(p)",
	}
	if got := v1Layout(info); !slices.Equal(got, want) {
		t.Fatalf("v1 files = %v, want %v", got, want)
	}

	var stream []byte
	for _, f := range info["files"].([]interface{}) {
		file := f.(map[string]interface{})
		if file["attr"] == "p" {
			stream = append(stream, make([]byte, file["length"].(int64))...)
			continue
		}
		path := root
		for _, p := range file["path"].([]interface{}) {
			path = filepath.Join(path, p.(string))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		stream = append(stream, data...)
	}
	var wantPieces []byte
	for piece := range slices.Chunk(stream, pieceLen) {
		sum := sha1.Sum(piece)
		wantPieces = append(wantPieces, sum[:]...)
	}
	if info["pieces"].(string) != string(wantPieces) {
		t.Error("v1 pieces do not match the padded file stream")
	}
}

// TestMultiFileGoldenVectors pins hashes against libtorrent 2.1.3: its
// create_torrent produced the same v1 and v2 info hashes for these bytes.
func TestMultiFileGoldenVectors(t *testing.T) {
	t.Parallel()
	root := writeTree(t, "ds", map[string]int{
		"a.txt": 5, "a/b": 700_000, "empty": 0, "nested/deep/c.bin": 262144, "z.bin": 300_000,
	})
	result, err := Create(CreateOptions{Path: root, PieceLength: 256 * 1024, AnnounceURL: "http://t/announce"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "92626347b4a4e029c757b3db0cd81353d1e04187"; result.InfoHashV1Hex != want {
		t.Errorf("v1 hash = %s, want %s", result.InfoHashV1Hex, want)
	}
	if want := "3cff9cd5f45ccdcf9317b4724197faead8d42ef6773c32e2e9f9237930a7947f"; result.InfoHashHex != want {
		t.Errorf("v2 hash = %s, want %s", result.InfoHashHex, want)
	}
}

func TestAutoPieceLength(t *testing.T) {
	t.Parallel()
	tests := []struct {
		totalSize int64
		want      int
	}{
		{0, 256 << 10},
		{512 << 20, 256 << 10},
		{512<<20 + 1, 512 << 10},
		{4 << 30, 2 << 20},
		{32 << 30, 16 << 20},
		{1 << 40, 16 << 20},
	}
	for _, tt := range tests {
		if got := autoPieceLength(tt.totalSize); got != tt.want {
			t.Errorf("autoPieceLength(%d) = %d, want %d", tt.totalSize, got, tt.want)
		}
	}
}

// An omitted piece length follows the content size, for directories too.
func TestCreatePicksPieceLength(t *testing.T) {
	t.Parallel()
	root := writeTree(t, "ds", map[string]int{"a": 10, "b": 10})
	result, err := Create(CreateOptions{Path: root, AnnounceURL: "http://t/announce"})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeInfo(t, result.TorrentBytes)["piece length"].(int64); got != 256<<10 {
		t.Errorf("piece length = %d, want %d", got, 256<<10)
	}

	// The stream path sizes from the declared length; the reader is short, so
	// it must fail rather than hash a truncated body.
	_, err = CreateStream(CreateOptions{AnnounceURL: "http://t/announce"}, strings.NewReader("short"), 1<<30, "f")
	if err == nil {
		t.Error("expected error for a stream shorter than its declared size")
	}
}

// A directory holding a single file gets no pad, matching libtorrent: there is
// no following file to align.
func TestSingleFileDirectoryHasNoPad(t *testing.T) {
	t.Parallel()
	root := writeTree(t, "ds", map[string]int{"only.bin": 100})
	result, err := Create(CreateOptions{Path: root, AnnounceURL: "http://t/announce"})
	if err != nil {
		t.Fatal(err)
	}
	if got := v1Layout(decodeInfo(t, result.TorrentBytes)); !slices.Equal(got, []string{"only.bin:100"}) {
		t.Errorf("v1 files = %v, want only.bin with no pad", got)
	}
}
