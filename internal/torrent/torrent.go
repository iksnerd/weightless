package torrent

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"math/bits"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zeebo/bencode"
)

const (
	BlockSize      = 16384     // 16 KiB — BEP 52 fixed block size for Merkle trees
	MinPieceLength = 16 * 1024 // 16 KiB per BEP 52

	// Bounds for the automatically chosen piece length. The count target keeps
	// large content's .torrent under the 16 MiB parse limit.
	minAutoPieceLength = 256 * 1024
	maxAutoPieceLength = 16 * 1024 * 1024
	targetMaxPieces    = 2048
)

// CreateOptions configures torrent creation.
type CreateOptions struct {
	Path        string   // file or directory to torrent
	Name        string   // torrent name (defaults to basename of Path)
	PieceLength int      // power of 2, >= MinPieceLength; 0 picks one from the content size
	AnnounceURL string   // tracker announce URL
	Private     bool     // if true, disables DHT/PEX (BEP 27)
	Comment     string   // optional comment
	Source      string   // source tag in info dict (e.g. "weightless.ai")
	CreatedBy   string   // created by field (e.g. "Weightless CLI v1.0")
	WebSeeds    []string // BEP 19 web seed URLs (top-level url-list; HTTP origin fallback)
}

// CreateResult holds the output of torrent creation.
type CreateResult struct {
	TorrentBytes  []byte   // bencoded .torrent file content
	InfoHash      [32]byte // SHA-256 of bencoded info dict (v2)
	InfoHashHex   string   // hex-encoded v2 info hash
	InfoHashV1    [20]byte // SHA-1 of bencoded info dict (v1)
	InfoHashV1Hex string   // hex-encoded v1 info hash
	MagnetLink    string   // full magnet URI
}

// fileResult holds the v1 + v2 hashing results for a single file.
type fileResult struct {
	size           int64
	v2Entry        map[string]interface{} // file tree entry (length, pieces root)
	pieceLayerHash [][32]byte             // piece layer for piece layers dict
	v1PiecesSHA1   []byte                 // concatenated SHA-1 hashes of each piece (v1)
}

// Create builds a hybrid BitTorrent v1+v2 (BEP 52) .torrent file.
// Hybrid format is required for compatibility with Transmission 4.x and most clients.
func Create(opts CreateOptions) (*CreateResult, error) {
	if opts.AnnounceURL == "" {
		return nil, fmt.Errorf("announce URL is required")
	}
	if err := validatePieceLength(opts.PieceLength); err != nil {
		return nil, err
	}
	if err := validateWebSeeds(opts.WebSeeds); err != nil {
		return nil, err
	}

	info, err := os.Stat(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("cannot access path: %w", err)
	}

	if opts.Name == "" {
		opts.Name = filepath.Base(opts.Path)
	}

	// Build the info dict with both v1 and v2 fields
	infoDict := newOrderedDict()
	pieceLayers := make(map[string]string)

	if info.IsDir() {
		err = buildDirHybrid(infoDict, pieceLayers, opts)
	} else {
		if opts.PieceLength == 0 {
			opts.PieceLength = autoPieceLength(info.Size())
		}
		err = buildSingleFileHybrid(infoDict, pieceLayers, opts)
	}
	if err != nil {
		return nil, err
	}

	return finalize(opts, infoDict, pieceLayers)
}

// validatePieceLength accepts 0 (choose automatically) or a BEP 52 length.
func validatePieceLength(pieceLen int) error {
	if pieceLen != 0 && (pieceLen < MinPieceLength || !isPowerOfTwo(pieceLen)) {
		return fmt.Errorf("piece length must be a power of 2 and >= %d, got %d", MinPieceLength, pieceLen)
	}
	return nil
}

// autoPieceLength returns the smallest piece length in the automatic range that
// keeps totalSize within targetMaxPieces, or the maximum for larger content.
func autoPieceLength(totalSize int64) int {
	pieceLen := minAutoPieceLength
	for pieceLen < maxAutoPieceLength && totalSize > int64(pieceLen)*targetMaxPieces {
		pieceLen *= 2
	}
	return pieceLen
}

// validateWebSeeds checks each web seed is an absolute http(s) URL.
func validateWebSeeds(seeds []string) error {
	for _, ws := range seeds {
		u, err := url.Parse(ws)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("web seed must be an absolute http(s) URL, got %q", ws)
		}
	}
	return nil
}

// CreateStream builds a single-file hybrid torrent by hashing an io.Reader of
// known size — without persisting the data locally. Used by `wl create --stream`
// to torrentify a remote origin (e.g. a Hugging Face / Kaggle URL): the bytes
// are read once to compute hashes, and the origin URL is carried as a web seed.
func CreateStream(opts CreateOptions, r io.Reader, size int64, name string) (*CreateResult, error) {
	if opts.AnnounceURL == "" {
		return nil, fmt.Errorf("announce URL is required")
	}
	if err := validatePieceLength(opts.PieceLength); err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, fmt.Errorf("stream size must be known and positive, got %d", size)
	}
	if name == "" {
		return nil, fmt.Errorf("stream name is required")
	}
	if err := validateWebSeeds(opts.WebSeeds); err != nil {
		return nil, err
	}

	if opts.PieceLength == 0 {
		opts.PieceLength = autoPieceLength(size)
	}
	fr, err := hashReaderHybrid(r, size, opts.PieceLength, false)
	if err != nil {
		return nil, fmt.Errorf("hash stream: %w", err)
	}

	infoDict := newOrderedDict()
	pieceLayers := make(map[string]string)
	if err := populateSingleFileInfo(infoDict, pieceLayers, opts, fr, name); err != nil {
		return nil, err
	}
	return finalize(opts, infoDict, pieceLayers)
}

// finalize assembles the outer metainfo dict and computes the result.
func finalize(opts CreateOptions, infoDict *orderedDict, pieceLayers map[string]string) (*CreateResult, error) {
	infoBytes, err := bencode.EncodeBytes(infoDict)
	if err != nil {
		return nil, fmt.Errorf("bencode info dict: %w", err)
	}

	infoHash := sha256.Sum256(infoBytes)
	infoHashV1 := sha1.Sum(infoBytes)

	metaDict := newOrderedDict()
	metaDict.set("announce", opts.AnnounceURL)
	if opts.CreatedBy != "" {
		metaDict.set("created by", opts.CreatedBy)
	}
	metaDict.set("creation date", time.Now().Unix())
	if opts.Comment != "" {
		metaDict.set("comment", opts.Comment)
	}
	metaDict.set("info", infoDict)
	if len(pieceLayers) > 0 {
		metaDict.set("piece layers", pieceLayers)
	}
	// BEP 19 web seeds (top-level, outside the info dict so the info hash is
	// unaffected). Clients fall back to these HTTP origins when peers are scarce.
	if len(opts.WebSeeds) > 0 {
		metaDict.set("url-list", opts.WebSeeds)
	}

	torrentBytes, err := bencode.EncodeBytes(metaDict)
	if err != nil {
		return nil, fmt.Errorf("bencode metainfo: %w", err)
	}

	hashHex := hex.EncodeToString(infoHash[:])
	v1Hex := hex.EncodeToString(infoHashV1[:])
	// Hybrid magnet: include both v1 (btih) and v2 (btmh) hashes. The xt
	// values are fixed URN prefixes plus hex and need no escaping; dn and tr
	// are user-supplied and go through url.Values so spaces, "&", "#" etc.
	// cannot break the URI (ParseMagnet uses url.ParseQuery to decode).
	q := url.Values{}
	q.Set("dn", opts.Name)
	q.Set("tr", opts.AnnounceURL)
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&xt=urn:btmh:1220%s&%s",
		v1Hex, hashHex, q.Encode())

	return &CreateResult{
		TorrentBytes:  torrentBytes,
		InfoHash:      infoHash,
		InfoHashHex:   hashHex,
		InfoHashV1:    infoHashV1,
		InfoHashV1Hex: hex.EncodeToString(infoHashV1[:]),
		MagnetLink:    magnet,
	}, nil
}

// buildSingleFileHybrid populates the info dict for a single-file hybrid torrent.
func buildSingleFileHybrid(infoDict *orderedDict, pieceLayers map[string]string, opts CreateOptions) error {
	fr, err := hashFileHybrid(opts.Path, opts.PieceLength, false)
	if err != nil {
		return err
	}
	return populateSingleFileInfo(infoDict, pieceLayers, opts, fr, filepath.Base(opts.Path))
}

// populateSingleFileInfo fills the info dict from an already-computed fileResult.
// Shared by the on-disk (buildSingleFileHybrid) and streaming (CreateStream) paths.
func populateSingleFileInfo(infoDict *orderedDict, pieceLayers map[string]string, opts CreateOptions, fr *fileResult, filename string) error {
	// For single-file hybrid torrents, the file tree key and info.name must
	// both match the actual filename so clients can locate the file on disk.
	fileTree := map[string]interface{}{
		filename: map[string]interface{}{
			"": fr.v2Entry,
		},
	}

	// v2 fields
	infoDict.set("file tree", fileTree)
	// v1 field: length (single file)
	infoDict.set("length", int(fr.size))
	// v2 field
	infoDict.set("meta version", 2)
	// shared — use actual filename so v1 clients find the file correctly
	infoDict.set("name", filename)
	infoDict.set("piece length", opts.PieceLength)
	// v1 field: pieces (SHA-1 hashes)
	infoDict.set("pieces", string(fr.v1PiecesSHA1))
	// branding
	if opts.Source != "" {
		infoDict.set("source", opts.Source)
	}

	if opts.Private {
		infoDict.set("private", 1)
	}

	addPieceLayer(pieceLayers, fr)

	return nil
}

// Excluded reports whether a file or directory of this name is left out of a
// torrent made from a folder: it holds secrets, history or local state, and a
// published file cannot be recalled.
func Excluded(name string) bool {
	name = strings.ToLower(name)
	return name == ".git" || name == ".env" || strings.HasPrefix(name, ".env.") || name == ".wl-download"
}

// buildDirHybrid populates the info dict for a multi-file hybrid torrent.
//
// v1 and v2 must describe the same layout: the v1 files list follows the v2
// file tree's order, and with more than one file, every file ending off a piece
// boundary (the last one included) is followed by a BEP 47 pad file, so each
// file starts on a piece.
func buildDirHybrid(infoDict *orderedDict, pieceLayers map[string]string, opts CreateOptions) error {
	fileTree := make(map[string]interface{})
	var v1Files []map[string]interface{}
	var allV1Pieces []byte

	type fileInfo struct {
		relPath string
		absPath string
	}
	var files []fileInfo
	var totalSize int64

	// Walk visits each directory's names in byte order, which is the order of
	// the bencoded file tree. Sorting the joined paths would not be: it puts
	// "a.txt" before "a/b".
	err := filepath.Walk(opts.Path, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path != opts.Path && Excluded(info.Name()) {
			log.Printf("Leaving out %s", path)
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		relPath, err := filepath.Rel(opts.Path, path)
		if err != nil {
			return err
		}
		files = append(files, fileInfo{relPath: relPath, absPath: path})
		totalSize += info.Size()
		return nil
	})
	if err != nil {
		return err
	}

	if len(files) == 0 {
		return fmt.Errorf("no files found in directory: %s", opts.Path)
	}
	if opts.PieceLength == 0 {
		opts.PieceLength = autoPieceLength(totalSize)
	}

	// A lone file has no successor to align, so it is not padded (libtorrent
	// writes it the same way).
	isPadded := len(files) > 1

	for _, fi := range files {
		fr, err := hashFileHybrid(fi.absPath, opts.PieceLength, isPadded)
		if err != nil {
			return err
		}

		parts := strings.Split(filepath.ToSlash(fi.relPath), "/")

		// v2 file tree
		insertFileEntry(fileTree, parts, fr.v2Entry)
		addPieceLayer(pieceLayers, fr)

		// v1 files list and pieces
		v1Files = append(v1Files, map[string]interface{}{
			"length": int(fr.size),
			"path":   parts,
		})
		if padLen := padLength(fr.size, opts.PieceLength); isPadded && padLen > 0 {
			v1Files = append(v1Files, map[string]interface{}{
				"attr":   "p",
				"length": padLen,
				"path":   []string{".pad", strconv.Itoa(padLen)},
			})
		}
		allV1Pieces = append(allV1Pieces, fr.v1PiecesSHA1...)
	}

	// v2 fields
	infoDict.set("file tree", fileTree)
	// v1 field: files list
	infoDict.set("files", v1Files)
	// v2 field
	infoDict.set("meta version", 2)
	// shared
	infoDict.set("name", opts.Name)
	infoDict.set("piece length", opts.PieceLength)
	// v1 field: pieces
	infoDict.set("pieces", string(allV1Pieces))
	// branding
	if opts.Source != "" {
		infoDict.set("source", opts.Source)
	}

	if opts.Private {
		infoDict.set("private", 1)
	}

	return nil
}

// padLength is the number of zero bytes that bring size up to a piece boundary.
func padLength(size int64, pieceLen int) int {
	return int((int64(pieceLen) - size%int64(pieceLen)) % int64(pieceLen))
}

// addPieceLayer records a multi-piece file's v2 piece hashes under its root.
func addPieceLayer(pieceLayers map[string]string, fr *fileResult) {
	if len(fr.pieceLayerHash) == 0 {
		return
	}
	var concat []byte
	for _, h := range fr.pieceLayerHash {
		concat = append(concat, h[:]...)
	}
	pieceLayers[fr.v2Entry["pieces root"].(string)] = string(concat)
}

// hashFileHybrid reads a file and produces both v1 (SHA-1 pieces) and v2 (Merkle tree) data.
func hashFileHybrid(path string, pieceLen int, padToPiece bool) (*fileResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	return hashReaderHybrid(f, info.Size(), pieceLen, padToPiece)
}

// hashReaderHybrid computes the hybrid v1+v2 hashes for a single file of known
// size streamed from r. r is read exactly once (no seeking, nothing persisted),
// so it works for an HTTP body just as well as a local file. padToPiece hashes
// the last v1 piece as if zero-filled, for a file followed by a BEP 47 pad.
func hashReaderHybrid(r io.Reader, size int64, pieceLen int, padToPiece bool) (*fileResult, error) {
	if size == 0 {
		return &fileResult{
			size:    0,
			v2Entry: map[string]interface{}{"length": 0},
		}, nil
	}

	// Read in 16KiB blocks for the v2 Merkle tree
	// Simultaneously compute v1 SHA-1 piece hashes
	buf := make([]byte, BlockSize)
	var blockHashes [][32]byte
	var v1Pieces []byte
	sha1Hasher := sha1.New()
	bytesInPiece := 0
	var bytesRead int64

	for {
		n, err := io.ReadFull(r, buf)
		bytesRead += int64(n)
		if n > 0 {
			// v2: SHA-256 of each 16KiB block
			blockHashes = append(blockHashes, sha256.Sum256(buf[:n]))

			// v1: SHA-1 of each piece_length chunk
			sha1Hasher.Write(buf[:n])
			bytesInPiece += n
			if bytesInPiece >= pieceLen {
				v1Pieces = append(v1Pieces, sha1Hasher.Sum(nil)...)
				sha1Hasher.Reset()
				bytesInPiece = 0
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}

	// A truncated download ends like a clean EOF; hashing it would produce a
	// torrent no content can satisfy.
	if bytesRead != size {
		return nil, fmt.Errorf("read %d bytes, expected %d", bytesRead, size)
	}

	// Flush last partial v1 piece
	if bytesInPiece > 0 {
		if padToPiece {
			sha1Hasher.Write(make([]byte, pieceLen-bytesInPiece))
		}
		v1Pieces = append(v1Pieces, sha1Hasher.Sum(nil)...)
	}

	// v2: Build full Merkle tree from 16KiB block hashes
	tree := buildMerkleTree(blockHashes)
	root := tree[len(tree)-1][0]

	v2Entry := map[string]interface{}{
		"length":      int(size),
		"pieces root": string(root[:]),
	}

	// Extract piece layer if file spans multiple pieces
	numPieces := (int(size) + pieceLen - 1) / pieceLen
	var pieceLayerHashes [][32]byte
	if numPieces > 1 {
		pieceLayerHashes = extractPieceLayer(tree, pieceLen, numPieces)
	}

	return &fileResult{
		size:           size,
		v2Entry:        v2Entry,
		pieceLayerHash: pieceLayerHashes,
		v1PiecesSHA1:   v1Pieces,
	}, nil
}

// insertFileEntry places a file entry into the nested file tree dict.
func insertFileEntry(tree map[string]interface{}, parts []string, entry map[string]interface{}) {
	current := tree
	for i, part := range parts {
		if i == len(parts)-1 {
			current[part] = map[string]interface{}{
				"": entry,
			}
		} else {
			sub, ok := current[part]
			if !ok {
				sub = make(map[string]interface{})
				current[part] = sub
			}
			current = sub.(map[string]interface{})
		}
	}
}

// buildMerkleTree builds a complete Merkle tree from leaf hashes.
// Returns all levels: levels[0] = padded leaves, levels[len-1] = [root].
func buildMerkleTree(leaves [][32]byte) [][][32]byte {
	if len(leaves) == 0 {
		root := sha256.Sum256(make([]byte, 32))
		return [][][32]byte{{root}}
	}

	target := nextPowerOfTwo(len(leaves))
	// BEP 52: leaves past the end of the file stay 32 zero bytes.
	padded := make([][32]byte, target)
	copy(padded, leaves)

	var levels [][][32]byte
	levels = append(levels, padded)

	current := padded
	for len(current) > 1 {
		var next [][32]byte
		for i := 0; i < len(current); i += 2 {
			var combined [64]byte
			copy(combined[:32], current[i][:])
			copy(combined[32:], current[i+1][:])
			next = append(next, sha256.Sum256(combined[:]))
		}
		levels = append(levels, next)
		current = next
	}

	return levels
}

// extractPieceLayer extracts the piece layer from a Merkle tree.
func extractPieceLayer(tree [][][32]byte, pieceLen int, numPieces int) [][32]byte {
	blocksPerPiece := pieceLen / BlockSize
	level := bits.TrailingZeros(uint(blocksPerPiece))

	if level >= len(tree) {
		return nil
	}

	layer := tree[level]
	if numPieces > len(layer) {
		numPieces = len(layer)
	}

	return layer[:numPieces]
}

func isPowerOfTwo(n int) bool {
	return n > 0 && (n&(n-1)) == 0
}

func nextPowerOfTwo(n int) int {
	if isPowerOfTwo(n) {
		return n
	}
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}

type orderedDict struct {
	keys   []string
	values map[string]interface{}
}

func newOrderedDict() *orderedDict {
	return &orderedDict{values: make(map[string]interface{})}
}

func (d *orderedDict) set(key string, value interface{}) {
	if _, exists := d.values[key]; !exists {
		d.keys = append(d.keys, key)
	}
	d.values[key] = value
}

func (d *orderedDict) MarshalBencode() ([]byte, error) {
	sorted := make([]string, len(d.keys))
	copy(sorted, d.keys)
	sort.Strings(sorted)

	var buf []byte
	buf = append(buf, 'd')
	for _, k := range sorted {
		keyBytes, err := bencode.EncodeBytes(k)
		if err != nil {
			return nil, err
		}
		buf = append(buf, keyBytes...)

		valBytes, err := bencode.EncodeBytes(d.values[k])
		if err != nil {
			return nil, err
		}
		buf = append(buf, valBytes...)
	}
	buf = append(buf, 'e')
	return buf, nil
}

// BuildMetainfo wraps a bare info dict (e.g. fetched from a peer via BEP 9) into
// a minimal .torrent metainfo so it can be saved to disk. infoData must be the
// exact bencoded info dict — it is embedded verbatim so the info hash is
// preserved. announce is optional.
func BuildMetainfo(infoData []byte, announce string) ([]byte, error) {
	m := newOrderedDict()
	if announce != "" {
		m.set("announce", announce)
	}
	m.set("info", bencode.RawMessage(infoData))
	return bencode.EncodeBytes(m)
}
