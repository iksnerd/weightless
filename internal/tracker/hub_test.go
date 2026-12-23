package tracker

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"weightless/internal/hub"
	"weightless/internal/torrent"
)

const hubAdminKey = "admin-key"

type hubFixture struct {
	t    *testing.T
	url  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

// newHubFixture runs the hub and registry APIs over a real on-disk database
// with publisher "acme" created.
func newHubFixture(t *testing.T) *hubFixture {
	t.Helper()
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "hub.db"))
	t.Setenv("REGISTRY_KEY", hubAdminKey)
	db := MustOpenDB()
	t.Cleanup(func() { db.Close() })
	InitSchema()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/registry", HandleAPI)
	mux.HandleFunc("/api/registry/torrent", HandleTorrentDownload)
	RegisterHubRoutes(mux, NewRateLimiter(1e6, 1e6, 100))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	pub, priv, _ := ed25519.GenerateKey(nil)
	f := &hubFixture{t: t, url: ts.URL, pub: pub, priv: priv}
	if code, body := f.createPublisher("acme", hex.EncodeToString(pub), hubAdminKey); code != http.StatusCreated {
		t.Fatalf("create publisher: %d %s", code, body)
	}
	return f
}

func (f *hubFixture) do(method, path, key string, body []byte) (int, []byte) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.url+path, bytes.NewReader(body))
	if key != "" {
		req.Header.Set("X-Weightless-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (f *hubFixture) createPublisher(name, pubHex, key string) (int, string) {
	body, _ := json.Marshal(map[string]string{"name": name, "public_key": pubHex})
	code, b := f.do("POST", "/api/hub/publishers", key, body)
	return code, string(b)
}

// testTorrent builds a small real torrent; n picks distinct content.
func testTorrent(t *testing.T, n int) *torrent.CreateResult {
	t.Helper()
	data := "content " + strconv.Itoa(n)
	res, err := torrent.CreateStream(torrent.CreateOptions{AnnounceURL: "http://t/announce"},
		strings.NewReader(data), int64(len(data)), "w.bin")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *hubFixture) revision(n int, parent string) hub.PublishRequest {
	tor := testTorrent(f.t, n)
	r := hub.Revision{Publisher: "acme", Repo: "tiny", Type: "model", Parent: parent,
		InfoHash: tor.InfoHashHex, V1InfoHash: tor.InfoHashV1Hex, Message: "rev", CreatedAt: 1700000000}
	if err := r.Sign(f.priv); err != nil {
		f.t.Fatal(err)
	}
	return hub.PublishRequest{Revision: r, Torrent: tor.TorrentBytes}
}

// registryPost writes to the registry directly, as an operator does.
func (f *hubFixture) registryPost(fields map[string]any) (int, string) {
	body, _ := json.Marshal(fields)
	code, b := f.do("POST", "/api/registry", hubAdminKey, body)
	return code, string(b)
}

func (f *hubFixture) publish(r hub.PublishRequest) (int, string) {
	body, _ := json.Marshal(r)
	code, b := f.do("POST", "/api/hub/repos/"+r.Publisher+"/"+r.Repo+"/revisions", "", body)
	return code, string(b)
}

func (f *hubFixture) mustPublish(r hub.PublishRequest) {
	f.t.Helper()
	if code, b := f.publish(r); code != http.StatusCreated {
		f.t.Fatalf("publish: %d %s", code, b)
	}
}

func (f *hubFixture) repo(query string) hub.Repo {
	f.t.Helper()
	code, b := f.do("GET", "/api/hub/repos/acme/tiny"+query, "", nil)
	if code != http.StatusOK {
		f.t.Fatalf("get repo: %d %s", code, b)
	}
	var repo hub.Repo
	if err := json.Unmarshal(b, &repo); err != nil {
		f.t.Fatal(err)
	}
	return repo
}

func TestHubPublishAndRead(t *testing.T) {
	f := newHubFixture(t)
	first := f.revision(1, "")
	f.mustPublish(first)
	second := f.revision(2, first.ID)
	f.mustPublish(second)

	repo := f.repo("")
	if repo.Head != second.ID || repo.Type != "model" || repo.Total != 2 || repo.PublicKey != hex.EncodeToString(f.pub) {
		t.Fatalf("repo = %+v", repo)
	}
	if len(repo.History) != 2 || repo.History[0].Revision != second.Revision || repo.History[1].Revision != first.Revision {
		t.Fatalf("history = %+v", repo.History)
	}
	if page := f.repo("?limit=1&offset=1"); len(page.History) != 1 || page.History[0].ID != first.ID || page.Total != 2 {
		t.Fatalf("page = %+v", page)
	}

	code, b := f.do("GET", "/api/hub/repos/acme/tiny/revisions/"+first.ID, "", nil)
	var got hub.ServedRevision
	if code != http.StatusOK || json.Unmarshal(b, &got) != nil {
		t.Fatalf("get revision: %d %s", code, b)
	}
	if got.Revision != first.Revision || got.Verify(f.pub) != nil {
		t.Fatalf("revision did not round-trip: %+v", got)
	}

	if code, _ := f.do("GET", "/api/hub/repos/acme/tiny?limit=101", "", nil); code != http.StatusBadRequest {
		t.Errorf("limit=101: %d", code)
	}
	if code, _ := f.do("GET", "/api/hub/repos/acme/nope", "", nil); code != http.StatusNotFound {
		t.Errorf("unknown repo: %d", code)
	}
}

func TestHubPublisherCreationFailsClosed(t *testing.T) {
	f := newHubFixture(t)
	key := hex.EncodeToString(f.pub)
	if code, _ := f.createPublisher("other", key, ""); code != http.StatusUnauthorized {
		t.Errorf("no key: %d", code)
	}
	if code, _ := f.createPublisher("other", key, "wrong"); code != http.StatusUnauthorized {
		t.Errorf("wrong key: %d", code)
	}
	for _, bad := range [][2]string{{"Bad_Name", key}, {"other", "zz"}, {"other", key[:62]}} {
		if code, _ := f.createPublisher(bad[0], bad[1], hubAdminKey); code != http.StatusBadRequest {
			t.Errorf("publisher %v: %d", bad, code)
		}
	}
	newKey, _, _ := ed25519.GenerateKey(nil)
	if code, _ := f.createPublisher("acme", hex.EncodeToString(newKey), hubAdminKey); code != http.StatusConflict {
		t.Errorf("duplicate must not replace the key: %d", code)
	}
	// With no REGISTRY_KEY the registry is open, but publisher creation is not.
	t.Setenv("REGISTRY_KEY", "")
	if code, _ := f.createPublisher("other", key, ""); code != http.StatusForbidden {
		t.Errorf("unset REGISTRY_KEY: %d", code)
	}
}

func TestHubRejectsBadPublishes(t *testing.T) {
	f := newHubFixture(t)
	first := f.revision(1, "")

	forged := first
	forged.Message = "altered after signing"
	if code, _ := f.publish(forged); code != http.StatusForbidden {
		t.Errorf("tampered: %d", code)
	}

	_, stranger, _ := ed25519.GenerateKey(nil)
	wrongKey := first
	wrongKey.Sign(stranger)
	if code, _ := f.publish(wrongKey); code != http.StatusForbidden {
		t.Errorf("wrong key: %d", code)
	}

	unknown := first
	unknown.Publisher = "nobody"
	unknown.Sign(f.priv)
	if code, _ := f.publish(unknown); code != http.StatusNotFound {
		t.Errorf("unknown publisher: %d", code)
	}

	// The torrent must be the one the signature names.
	other := f.revision(2, "")
	for name, bad := range map[string][]byte{
		"another torrent": other.Torrent,
		"no torrent":      nil,
		"not a torrent":   []byte("junk"),
		"path traversal":  []byte("d4:infod5:filesld6:lengthi1e4:pathl2:..1:xeee4:name1:n12:piece lengthi16384eee"),
	} {
		r := first
		r.Torrent = bad
		if code, body := f.publish(r); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}

	otherV1 := first
	otherV1.V1InfoHash = strings.Repeat("e", 40)
	otherV1.Sign(f.priv)
	if code, _ := f.publish(otherV1); code != http.StatusUnprocessableEntity {
		t.Errorf("v1 hash differing from the torrent: %d", code)
	}

	// Path and body must name the same repository.
	body, _ := json.Marshal(first)
	if code, _ := f.do("POST", "/api/hub/repos/acme/elsewhere/revisions", "", body); code != http.StatusBadRequest {
		t.Errorf("path/body mismatch: %d", code)
	}
	for name, bad := range map[string][]byte{
		"unknown field": bytes.Replace(body, []byte(`{`), []byte(`{"extra":1,`), 1),
		"trailing data": append(append([]byte{}, body...), []byte(`{}`)...),
		"oversized":     append(bytes.Repeat([]byte(" "), 23<<20), body...),
		"not json":      []byte("x"),
	} {
		if code, _ := f.do("POST", "/api/hub/repos/acme/tiny/revisions", "", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}

	// None of the above may have left a repository behind.
	if code, _ := f.do("GET", "/api/hub/repos/acme/tiny", "", nil); code != http.StatusNotFound {
		t.Errorf("rejected publishes created the repo: %d", code)
	}
}

func TestHubWrongParentAndReplay(t *testing.T) {
	f := newHubFixture(t)
	orphan := f.revision(3, strings.Repeat("a", 64))
	if code, _ := f.publish(orphan); code != http.StatusConflict {
		t.Errorf("parent on a new repo: %d", code)
	}
	first := f.revision(1, "")
	f.mustPublish(first)
	second := f.revision(2, first.ID)
	f.mustPublish(second)

	for name, r := range map[string]hub.PublishRequest{
		"replay first": first,
		"replay head":  second,
		"stale parent": f.revision(4, first.ID),
		"no parent":    f.revision(5, ""),
	} {
		code, body := f.publish(r)
		if code != http.StatusConflict || !strings.Contains(body, second.ID) {
			t.Errorf("%s: %d %s (want 409 naming the head)", name, code, body)
		}
	}

	dataset := f.revision(6, second.ID)
	dataset.Type = "dataset"
	dataset.Sign(f.priv)
	if code, _ := f.publish(dataset); code != http.StatusConflict {
		t.Errorf("type change: %d", code)
	}
	if repo := f.repo(""); repo.Head != second.ID || repo.Total != 2 {
		t.Fatalf("repo changed: %+v", repo)
	}
}

func TestHubConcurrentPublishesHaveOneWinner(t *testing.T) {
	f := newHubFixture(t)
	first := f.revision(1, "")
	f.mustPublish(first)

	var children []hub.PublishRequest
	for n := 2; n < 10; n++ {
		children = append(children, f.revision(n, first.ID))
	}
	codes := make(chan int, len(children))
	var wg sync.WaitGroup
	for _, r := range children {
		wg.Go(func() {
			code, _ := f.publish(r)
			codes <- code
		})
	}
	wg.Wait()
	close(codes)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	if count[http.StatusCreated] != 1 || count[http.StatusConflict] != len(children)-1 {
		t.Fatalf("status codes = %v", count)
	}
	if repo := f.repo(""); repo.Total != 2 {
		t.Fatalf("total = %d", repo.Total)
	}
}

func TestHubDoesNotServeBlockedHashes(t *testing.T) {
	f := newHubFixture(t)
	first := f.revision(1, "")
	f.mustPublish(first)
	second := f.revision(2, first.ID)
	f.mustPublish(second)

	if code, b := f.do("DELETE", "/api/registry?info_hash="+second.V1InfoHash, hubAdminKey, nil); code != http.StatusOK {
		t.Fatalf("takedown: %d %s", code, b)
	}

	path := "/api/hub/repos/acme/tiny/revisions/" + second.ID
	if code, b := f.do("GET", path, "", nil); code != http.StatusGone || strings.Contains(string(b), second.InfoHash) {
		t.Errorf("blocked revision: %d %s", code, b)
	}
	repo := f.repo("")
	head := repo.History[0]
	if repo.Head != second.ID || !head.Blocked || head.ID != second.ID || head.Parent != first.ID {
		t.Errorf("head = %+v", head)
	}
	if head.InfoHash != "" || head.V1InfoHash != "" || head.Signature != "" || head.Message != "" {
		t.Errorf("blocked revision leaks content: %+v", head)
	}
	if repo.History[1].Blocked {
		t.Error("unrelated revision marked blocked")
	}

	// A new revision may not point at the blocked hash, and may replace the head.
	again := second
	again.Parent = second.ID
	again.Sign(f.priv)
	if code, _ := f.publish(again); code != http.StatusGone {
		t.Errorf("publishing a blocked hash: %d", code)
	}
	f.mustPublish(f.revision(3, second.ID))
}

func TestHubPublishRegistersTorrentWithoutRegistryKey(t *testing.T) {
	f := newHubFixture(t)
	first := f.revision(1, "")
	f.mustPublish(first) // f.publish sends no API key

	var name, publisher, category string
	var size int64
	if err := DB.QueryRow("SELECT name, publisher, category, size FROM registry WHERE info_hash = ? AND v1_info_hash = ?",
		first.InfoHash, first.V1InfoHash).Scan(&name, &publisher, &category, &size); err != nil {
		t.Fatal(err)
	}
	if name != "acme/tiny" || publisher != "acme" || category != "models" || size != int64(len("content 1")) {
		t.Errorf("entry = %q %q %q %d", name, publisher, category, size)
	}
	if code, b := f.do("GET", "/api/registry/torrent?info_hash="+first.InfoHash, "", nil); code != http.StatusOK || !bytes.Equal(b, first.Torrent) {
		t.Errorf("torrent: %d", code)
	}
	// Direct registry writes still need the key.
	if code, _ := f.do("POST", "/api/registry", "", []byte(`{"info_hash":"a","name":"b"}`)); code != http.StatusUnauthorized {
		t.Errorf("unauthenticated registry POST: %d", code)
	}
}

func TestHubPublishKeepsExistingRegistryEntry(t *testing.T) {
	f := newHubFixture(t)
	rev := f.revision(1, "")
	if code, b := f.registryPost(map[string]any{"info_hash": rev.InfoHash, "v1_info_hash": rev.V1InfoHash,
		"name": "original", "publisher": "someone", "license": "MIT", "torrent_data": rev.Torrent}); code != http.StatusCreated {
		t.Fatalf("register: %d %s", code, b)
	}
	f.mustPublish(rev)
	var name, publisher, license string
	DB.QueryRow("SELECT name, publisher, license FROM registry WHERE info_hash = ?", rev.InfoHash).Scan(&name, &publisher, &license)
	if name != "original" || publisher != "someone" || license != "MIT" {
		t.Errorf("entry overwritten: %q %q %q", name, publisher, license)
	}
}

func TestHubRejectedPublishRegistersNothing(t *testing.T) {
	f := newHubFixture(t)
	f.publish(f.revision(1, strings.Repeat("a", 64)))
	var n int
	DB.QueryRow("SELECT COUNT(*) FROM registry").Scan(&n)
	if n != 0 {
		t.Errorf("registry rows = %d", n)
	}
}

func TestBlockedHashCannotComeBack(t *testing.T) {
	f := newHubFixture(t)
	tor := testTorrent(t, 1)
	entry := map[string]any{"info_hash": tor.InfoHashHex, "v1_info_hash": tor.InfoHashV1Hex,
		"name": "x", "torrent_data": tor.TorrentBytes}
	if code, b := f.registryPost(entry); code != http.StatusCreated {
		t.Fatalf("register: %d %s", code, b)
	}
	f.do("DELETE", "/api/registry?info_hash="+tor.InfoHashHex, hubAdminKey, nil)

	for name, fields := range map[string]map[string]any{
		"same entry":                 entry,
		"v2 only":                    {"info_hash": tor.InfoHashHex, "name": "x"},
		"as v1 of new":               {"info_hash": "new", "v1_info_hash": tor.InfoHashV1Hex, "name": "x"},
		"upper case":                 {"info_hash": strings.ToUpper(tor.InfoHashHex), "name": "x"},
		"torrent under another hash": {"info_hash": "other", "name": "x", "torrent_data": tor.TorrentBytes},
	} {
		if code, _ := f.registryPost(fields); code != http.StatusGone {
			t.Errorf("registry POST %s: %d", name, code)
		}
	}
	if code, _ := f.publish(f.revision(1, "")); code != http.StatusGone {
		t.Errorf("hub publish: %d", code)
	}

	// Rows written before this check existed must not be served either.
	for _, hash := range []string{tor.InfoHashHex, "disguised"} {
		if _, err := DB.Exec("INSERT OR REPLACE INTO registry (info_hash, name, torrent_data) VALUES (?, 'x', ?)",
			hash, tor.TorrentBytes); err != nil {
			t.Fatal(err)
		}
		if code, _ := f.do("GET", "/api/registry/torrent?info_hash="+hash, "", nil); code != http.StatusGone {
			t.Errorf("download %s: %d", hash, code)
		}
	}
}

func TestHubListsReposNewestPublishFirst(t *testing.T) {
	f := newHubFixture(t)
	list := func(query string) hub.RepoList {
		t.Helper()
		code, b := f.do("GET", "/api/hub/repos"+query, "", nil)
		if code != http.StatusOK {
			t.Fatalf("list %q: %d %s", query, code, b)
		}
		var l hub.RepoList
		if err := json.Unmarshal(b, &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	other := func(n int, name, repoType string) hub.PublishRequest {
		tor := testTorrent(t, n)
		r := hub.Revision{Publisher: "acme", Repo: name, Type: repoType,
			InfoHash: tor.InfoHashHex, V1InfoHash: tor.InfoHashV1Hex, Message: name, CreatedAt: 1700000001}
		if err := r.Sign(f.priv); err != nil {
			t.Fatal(err)
		}
		return hub.PublishRequest{Revision: r, Torrent: tor.TorrentBytes}
	}

	if l := list(""); l.Total != 0 || l.Repos == nil || len(l.Repos) != 0 {
		t.Fatalf("empty hub = %+v", l)
	}

	first := f.revision(1, "")
	f.mustPublish(first)
	f.mustPublish(other(2, "corpus", "dataset"))
	second := f.revision(3, first.ID) // acme/tiny becomes the newest again
	f.mustPublish(second)

	l := list("")
	if l.Total != 2 || len(l.Repos) != 2 || l.Repos[0].Name != "tiny" || l.Repos[1].Name != "corpus" {
		t.Fatalf("list = %+v", l)
	}
	want := hub.RepoSummary{Publisher: "acme", Name: "tiny", Type: "model", Head: second.ID,
		Revisions: 2, UpdatedAt: 1700000000, Message: "rev"}
	if l.Repos[0] != want {
		t.Errorf("summary = %+v, want %+v", l.Repos[0], want)
	}
	if l := list("?type=dataset"); l.Total != 1 || l.Repos[0].Name != "corpus" {
		t.Errorf("datasets = %+v", l)
	}
	if l := list("?limit=1&offset=1"); l.Total != 2 || len(l.Repos) != 1 || l.Repos[0].Name != "corpus" {
		t.Errorf("page = %+v", l)
	}
	if code, _ := f.do("GET", "/api/hub/repos?type=other", "", nil); code != http.StatusBadRequest {
		t.Errorf("unknown type: %d, want 400", code)
	}

	// A taken-down head stays listed, without what it pointed at or said.
	if _, err := DB.Exec("INSERT INTO blocklist (info_hash) VALUES (?)", second.InfoHash); err != nil {
		t.Fatal(err)
	}
	if got := list("?type=model").Repos[0]; !got.Blocked || got.Message != "" {
		t.Errorf("blocked head = %+v", got)
	}
}
