package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	abencode "github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/zeebo/bencode"

	wtorrent "weightless/internal/torrent"
)

const testPieceLength = 32 << 10

// swarmTracker is a tracker that hands every peer the others and records what
// they announced.
type swarmTracker struct {
	*httptest.Server
	mu        sync.Mutex
	peers     map[string]uint16 // peer id -> port
	announces []map[string]string
}

func newSwarmTracker(t *testing.T) *swarmTracker {
	t.Helper()
	tr := &swarmTracker{peers: map[string]uint16{}}
	tr.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		port, _ := strconv.Atoi(q.Get("port"))
		tr.mu.Lock()
		defer tr.mu.Unlock()
		seen := map[string]string{}
		for k := range q {
			seen[k] = q.Get(k)
		}
		tr.announces = append(tr.announces, seen)

		id := q.Get("peer_id")
		var compact []byte
		for other, p := range tr.peers {
			if other != id {
				compact = binary.BigEndian.AppendUint16(append(compact, 127, 0, 0, 1), p)
			}
		}
		if q.Get("event") == EventStopped {
			delete(tr.peers, id)
		} else {
			tr.peers[id] = uint16(port)
		}
		data, _ := bencode.EncodeBytes(dict{"interval": 1800, "peers": string(compact)})
		w.Write(data)
	}))
	t.Cleanup(tr.Close)
	return tr
}

func (tr *swarmTracker) waitForPeer(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		tr.mu.Lock()
		n := len(tr.peers)
		tr.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("seeder never announced")
}

// announcesBy returns the announces of the peer that sent the last one.
func (tr *swarmTracker) announcesBy() []map[string]string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	id := tr.announces[len(tr.announces)-1]["peer_id"]
	return slices.DeleteFunc(slices.Clone(tr.announces), func(a map[string]string) bool { return a["peer_id"] != id })
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func writeFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// hybridTorrent builds a v1+v2 torrent of root with the engine's own creator.
func hybridTorrent(t *testing.T, root string, webSeeds ...string) []byte {
	t.Helper()
	info := metainfo.Info{PieceLength: testPieceLength}
	layers, err := info.BuildHybridFromFilePath(root)
	if err != nil {
		t.Fatal(err)
	}
	infoBytes, err := abencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	mi := metainfo.MetaInfo{InfoBytes: infoBytes, PieceLayers: layers, UrlList: webSeeds}
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func startSeeder(t *testing.T, tracker *swarmTracker, torrentBytes []byte, dataPath string) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Seed(ctx, SeedOptions{TorrentBytes: torrentBytes, DataPath: dataPath, AnnounceURL: tracker.URL + "/announce"})
	}()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Seed: %v", err)
		}
	})
	t.Cleanup(stop)
	tracker.waitForPeer(t)
	return stop
}

func download(t *testing.T, tracker *swarmTracker, opts DownloadOptions) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts.AnnounceURL = tracker.URL + "/announce"
	if opts.OnMetadata == nil {
		opts.OnMetadata = func([]byte, wtorrent.TorrentMeta) error { return nil }
	}
	if err := Download(ctx, opts); err != nil {
		t.Fatalf("Download: %v", err)
	}
}

func assertFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: content differs (%d bytes, want %d)", name, len(got), len(want))
		}
	}
}

func TestDownloadMultiFileFromSeeder(t *testing.T) {
	files := map[string][]byte{"a.bin": randomBytes(100_000), "sub/b.bin": randomBytes(5), "z.bin": randomBytes(40_000)}
	source := filepath.Join(t.TempDir(), "set")
	writeFiles(t, source, files)
	torrentBytes := hybridTorrent(t, source)
	tracker := newSwarmTracker(t)
	startSeeder(t, tracker, torrentBytes, source)

	outDir := t.TempDir()
	download(t, tracker, DownloadOptions{TorrentBytes: torrentBytes, OutputDir: outDir})

	assertFiles(t, outDir, files)
	// Padding files are never written.
	if _, err := os.Stat(filepath.Join(outDir, ".pad")); !os.IsNotExist(err) {
		t.Errorf(".pad exists (err = %v)", err)
	}

	var events []string
	announces := tracker.announcesBy()
	for _, a := range announces {
		events = append(events, a["event"])
	}
	if want := []string{EventStarted, EventCompleted, EventStopped}; !slices.Equal(events, want) {
		t.Fatalf("events = %q, want %q", events, want)
	}
	completed := announces[1]
	if completed["left"] != "0" || completed["downloaded"] != "140005" {
		t.Errorf("completed announce left=%s downloaded=%s, want 0 and 140005", completed["left"], completed["downloaded"])
	}
}

// Only what is missing or wrong on disk is fetched again.
func TestDownloadResumesPartialData(t *testing.T) {
	content := randomBytes(10 * testPieceLength)
	source := filepath.Join(t.TempDir(), "model.bin")
	writeFiles(t, filepath.Dir(source), map[string][]byte{"model.bin": content})
	torrentBytes := hybridTorrent(t, source)
	tracker := newSwarmTracker(t)
	startSeeder(t, tracker, torrentBytes, source)

	// An earlier run, then cut back to what an interrupted one leaves.
	outDir := t.TempDir()
	download(t, tracker, DownloadOptions{TorrentBytes: torrentBytes, OutputDir: outDir})
	if err := os.Remove(filepath.Join(outDir, "model.bin")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, outDir, map[string][]byte{"model.bin.part": content[:7*testPieceLength]})
	download(t, tracker, DownloadOptions{TorrentBytes: torrentBytes, OutputDir: outDir})

	assertFiles(t, outDir, map[string][]byte{"model.bin": content})
	announces := tracker.announcesBy()
	want := strconv.Itoa(3 * testPieceLength)
	if got := announces[0]["left"]; got != want {
		t.Errorf("left on start = %s, want %s", got, want)
	}
	if got := announces[len(announces)-1]["downloaded"]; got != want {
		t.Errorf("downloaded = %s, want %s", got, want)
	}
}

func TestDownloadFromWebSeedOnly(t *testing.T) {
	for label, files := range map[string]map[string][]byte{
		"single file": {"model.bin": randomBytes(100_000)},
		"multi file":  {"set/a b.bin": randomBytes(70_000), "set/c.bin": randomBytes(10)},
	} {
		t.Run(label, func(t *testing.T) {
			origin := t.TempDir()
			writeFiles(t, origin, files)
			server := httptest.NewServer(http.FileServer(http.Dir(origin)))
			defer server.Close()

			root, outFiles := filepath.Join(origin, "model.bin"), files
			if label == "multi file" {
				root = filepath.Join(origin, "set")
				outFiles = map[string][]byte{"a b.bin": files["set/a b.bin"], "c.bin": files["set/c.bin"]}
			}
			torrentBytes := hybridTorrent(t, root)

			outDir := t.TempDir()
			download(t, newSwarmTracker(t), DownloadOptions{
				TorrentBytes: torrentBytes,
				WebSeeds:     []string{server.URL + "/"},
				OutputDir:    outDir,
			})
			assertFiles(t, outDir, outFiles)
		})
	}
}

func TestDownloadFetchesMetadataFromPeers(t *testing.T) {
	content := randomBytes(100_000)
	source := filepath.Join(t.TempDir(), "model.bin")
	writeFiles(t, filepath.Dir(source), map[string][]byte{"model.bin": content})
	torrentBytes := hybridTorrent(t, source)
	tracker := newSwarmTracker(t)
	startSeeder(t, tracker, torrentBytes, source)

	mi, err := metainfo.Load(bytes.NewReader(torrentBytes))
	if err != nil {
		t.Fatal(err)
	}
	var fetched []byte
	outDir := t.TempDir()
	download(t, tracker, DownloadOptions{
		Magnet:    wtorrent.Magnet{InfoHashV1: mi.HashInfoBytes().HexString()},
		OutputDir: outDir,
		OnMetadata: func(tb []byte, meta wtorrent.TorrentMeta) error {
			fetched = tb
			return nil
		},
	})
	assertFiles(t, outDir, map[string][]byte{"model.bin": content})
	if _, err := wtorrent.Parse(fetched); err != nil {
		t.Errorf("rebuilt torrent does not parse: %v", err)
	}
}

func TestSeedReportsUploadOnExit(t *testing.T) {
	source := filepath.Join(t.TempDir(), "model.bin")
	writeFiles(t, filepath.Dir(source), map[string][]byte{"model.bin": randomBytes(100_000)})
	torrentBytes := hybridTorrent(t, source)
	tracker := newSwarmTracker(t)
	stop := startSeeder(t, tracker, torrentBytes, source)
	download(t, tracker, DownloadOptions{TorrentBytes: torrentBytes, OutputDir: t.TempDir()})

	stop()
	announces := tracker.announcesBy()
	last, previous := announces[len(announces)-1], announces[len(announces)-2]
	if last["event"] != EventStopped || previous["uploaded"] != "100000" || previous["event"] != "" {
		t.Errorf("exit announces = %v then %v, want uploaded=100000 then stopped", previous, last)
	}
}

func TestSeedRejectsWrongData(t *testing.T) {
	source := filepath.Join(t.TempDir(), "model.bin")
	writeFiles(t, filepath.Dir(source), map[string][]byte{"model.bin": randomBytes(100_000)})
	torrentBytes := hybridTorrent(t, source)

	for label, content := range map[string][]byte{"wrong bytes": randomBytes(100_000), "too long": randomBytes(100_001)} {
		writeFiles(t, filepath.Dir(source), map[string][]byte{"model.bin": content})
		err := Seed(context.Background(), SeedOptions{TorrentBytes: torrentBytes, DataPath: source, AnnounceURL: "http://127.0.0.1:1/announce"})
		if err == nil {
			t.Errorf("%s: expected an error", label)
		}
		assertFiles(t, filepath.Dir(source), map[string][]byte{"model.bin": content})
		assertOnlyEntry(t, filepath.Dir(source), "model.bin")
	}
}

func TestPublicAnnounceURLDropsThePasskey(t *testing.T) {
	for in, want := range map[string]string{
		"http://t.example/announce/alice.abc":   "http://t.example/announce",
		"http://t.example/x/announce/alice.abc": "http://t.example/x/announce",
		"http://t.example/announce":             "http://t.example/announce",
		"http://announce.example/a":             "http://announce.example/a",
		"":                                      "",
	} {
		if got := publicAnnounceURL(in); got != want {
			t.Errorf("publicAnnounceURL(%q) = %q, want %q", in, got, want)
		}
	}
}
