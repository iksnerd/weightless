package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"weightless/internal/torrent"
	"weightless/internal/tracker"
)

type hubEnv struct {
	url        string
	key        string // publisher key file
	downloaded []getOpts
	// tamper, when set, rewrites GET responses on the way to the client.
	tamper func(path, body string) string
}

// newHubEnv runs a real tracker API, creates publisher "acme" with a fresh key,
// and records what `wl pull` hands to the download path.
func newHubEnv(t *testing.T) *hubEnv {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("WL_CONFIG_DIR", filepath.Join(dir, "config"))
	t.Setenv("DB_PATH", filepath.Join(dir, "hub.db"))
	t.Setenv("REGISTRY_KEY", "admin")
	db := tracker.MustOpenDB()
	t.Cleanup(func() { db.Close() })
	tracker.InitSchema()

	env := &hubEnv{key: filepath.Join(dir, "config", "key")}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/registry", tracker.HandleAPI)
	mux.HandleFunc("/api/registry/torrent", tracker.HandleTorrentDownload)
	mux.HandleFunc("/announce", tracker.HandleAnnounce)
	tracker.RegisterHubRoutes(mux, tracker.NewRateLimiter(1e6, 1e6, 100))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if env.tamper == nil || r.Method != http.MethodGet {
			mux.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		w.Write([]byte(env.tamper(r.URL.Path, rec.Body.String())))
	}))
	t.Cleanup(ts.Close)
	env.url = ts.URL

	old := hubDownload
	t.Cleanup(func() { hubDownload = old })
	hubDownload = func(o getOpts) error {
		env.downloaded = append(env.downloaded, o)
		return nil
	}

	env.addPublisher(t, env.key)
	return env
}

// addPublisher generates a key at keyPath and registers it as "acme",
// replacing any earlier key as a compromised or hostile registry could.
func (e *hubEnv) addPublisher(t *testing.T, keyPath string) {
	t.Helper()
	if err := runKeygen(keyPath); err != nil {
		t.Fatal(err)
	}
	priv, err := loadKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tracker.DB.Exec("INSERT OR REPLACE INTO hub_publishers (name, public_key, created_at) VALUES ('acme', ?, 0)",
		hex.EncodeToString(priv.Public().(ed25519.PublicKey))); err != nil {
		t.Fatal(err)
	}
}

func (e *hubEnv) publish(t *testing.T, content string) string {
	t.Helper()
	path := testFile(t, "weights.bin", []byte(content))
	id, err := runPublish(publishOpts{path: path, ref: "acme/tiny", repoType: "model",
		keyPath: e.key, trackerURL: e.url, pieceLen: 0})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	return id
}

func (e *hubEnv) pull(ref string) error {
	return runPull(pullOpts{ref: ref, trackerURL: e.url, outputDir: "out"})
}

func TestKeygen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "key")
	if err := runKeygen(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info.Mode(), err)
	}
	before, _ := os.ReadFile(path)
	if err := runKeygen(path); err == nil {
		t.Fatal("overwrote an existing key")
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("key file changed")
	}
}

func TestPublishThenPull(t *testing.T) {
	env := newHubEnv(t)
	first := env.publish(t, "v1 weights")
	second := env.publish(t, "v2 weights")

	if err := env.pull("acme/tiny"); err != nil {
		t.Fatalf("pull head: %v", err)
	}
	if err := env.pull("acme/tiny@" + first); err != nil {
		t.Fatalf("pull revision: %v", err)
	}
	if first == second || len(env.downloaded) != 2 {
		t.Fatalf("downloads = %d", len(env.downloaded))
	}
	head, old := env.downloaded[0], env.downloaded[1]
	if head.magnetURI == old.magnetURI || head.outputDir != "out" {
		t.Fatalf("head %+v old %+v", head, old)
	}
	mag, err := torrent.ParseMagnet(head.magnetURI)
	if err != nil || mag.InfoHashV1 == "" || mag.InfoHashV2 == "" || mag.DisplayName != "tiny" {
		t.Fatalf("magnet %q: %+v %v", head.magnetURI, mag, err)
	}
	if len(mag.Trackers) != 1 || mag.Trackers[0] != env.url+"/announce" {
		t.Errorf("trackers = %v", mag.Trackers)
	}
}

func TestPullDefaultsToAFolderPerRepository(t *testing.T) {
	env := newHubEnv(t)
	env.publish(t, "v1 weights")
	if err := runPull(pullOpts{ref: "acme/tiny", trackerURL: env.url}); err != nil {
		t.Fatal(err)
	}
	got := env.downloaded[0]
	if got.outputDir != filepath.Join("acme", "tiny") || got.owner != "acme/tiny" {
		t.Errorf("outputDir %q owner %q", got.outputDir, got.owner)
	}
}

func TestPullRejectsWhatDoesNotVerify(t *testing.T) {
	env := newHubEnv(t)
	first := env.publish(t, "v1 weights")
	second := env.publish(t, "v2 weights")

	get := func(id string) map[string]any {
		var m map[string]any
		resp, err := http.Get(env.url + "/api/hub/repos/acme/tiny/revisions/" + id)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	oldRev := get(first)

	type tamperCase struct {
		ref    string
		tamper func(path, body string) string
	}
	cases := map[string]tamperCase{
		"altered message": {"acme/tiny", func(_, b string) string { return strings.ReplaceAll(b, `"message":""`, `"message":"x"`) }},
		"a different revision than asked": {"acme/tiny@" + second, func(path, b string) string {
			if !strings.Contains(path, "/api/hub/") {
				return b
			}
			j, _ := json.Marshal(oldRev)
			return string(j)
		}},
		"head missing from history": {"acme/tiny", func(_, b string) string {
			return strings.Replace(b, `"head":"`+second, `"head":"`+first, 1)
		}},
		"wrong torrent for the signed hash": {"acme/tiny", func(path, b string) string {
			if path != "/api/registry/torrent" {
				return b
			}
			return "d4:infod6:lengthi1e4:name1:x12:piece lengthi16384eee"
		}},
	}
	hash2 := get(second)["info_hash"].(string)
	cases["swapped hash"] = tamperCase{"acme/tiny@" + second, func(_, b string) string {
		return strings.ReplaceAll(b, hash2, oldRev["info_hash"].(string))
	}}

	for name, c := range cases {
		env.tamper = c.tamper
		if err := env.pull(c.ref); err == nil {
			t.Errorf("%s: pull succeeded", name)
		}
		env.tamper = nil
	}
	if len(env.downloaded) != 0 {
		t.Fatalf("downloaded despite failed verification: %d", len(env.downloaded))
	}
	if pins, _ := os.ReadDir(filepath.Join(os.Getenv("WL_CONFIG_DIR"), "pins")); len(pins) != 0 {
		t.Errorf("a key was pinned by a failed pull: %v", pins)
	}
}

func TestPullPinsPublisherKey(t *testing.T) {
	env := newHubEnv(t)
	env.publish(t, "v1 weights")
	if err := env.pull("acme/tiny"); err != nil {
		t.Fatal(err)
	}

	// The registry now serves a different key with a validly signed history.
	tracker.DB.Exec("DELETE FROM hub_repos")
	tracker.DB.Exec("DELETE FROM hub_revisions")
	env.key = filepath.Join(t.TempDir(), "attacker-key")
	env.addPublisher(t, env.key)
	env.publish(t, "malicious weights")

	err := env.pull("acme/tiny")
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("err = %v, want changed-key failure", err)
	}
	if len(env.downloaded) != 1 {
		t.Fatalf("downloads = %d", len(env.downloaded))
	}
}

func TestPublishErrors(t *testing.T) {
	env := newHubEnv(t)
	path := testFile(t, "w.bin", []byte("data"))
	base := publishOpts{path: path, ref: "acme/tiny", repoType: "model", keyPath: env.key,
		trackerURL: env.url, pieceLen: 0}

	for name, mutate := range map[string]func(*publishOpts){
		"bad ref":           func(o *publishOpts) { o.ref = "Acme/../x" },
		"pinned revision":   func(o *publishOpts) { o.ref = "acme/tiny@" + strings.Repeat("a", 64) },
		"new repo, no type": func(o *publishOpts) { o.repoType = "" },
		"unknown publisher": func(o *publishOpts) { o.ref = "nobody/tiny" },
		"missing key":       func(o *publishOpts) { o.keyPath = "nope" },
	} {
		o := base
		mutate(&o)
		if _, err := runPublish(o); err == nil {
			t.Errorf("%s: succeeded", name)
		}
	}

	env.publish(t, "data")
	// An existing repository supplies its own type.
	o := base
	o.repoType, o.path = "", testFile(t, "w2.bin", []byte("more"))
	if _, err := runPublish(o); err != nil {
		t.Errorf("publish to existing repo without --type: %v", err)
	}
}

// setHead moves the repository head, as a registry serving stale data would.
func setHead(t *testing.T, id string) {
	t.Helper()
	if _, err := tracker.DB.Exec("UPDATE hub_repos SET head = ?", id); err != nil {
		t.Fatal(err)
	}
}

func TestPullRefusesRolledBackHead(t *testing.T) {
	env := newHubEnv(t)
	first := env.publish(t, "one")
	second := env.publish(t, "two")
	if err := env.pull("acme/tiny"); err != nil {
		t.Fatal(err)
	}
	// Same head again is fine.
	if err := env.pull("acme/tiny"); err != nil {
		t.Fatalf("unchanged head: %v", err)
	}

	setHead(t, first)
	if err := env.pull("acme/tiny"); err == nil || !strings.Contains(err.Error(), "descend") {
		t.Errorf("rollback: %v", err)
	}
	// A fork from before the last seen revision.
	env.publish(t, "fork")
	if err := env.pull("acme/tiny"); err == nil || !strings.Contains(err.Error(), "descend") {
		t.Errorf("fork: %v", err)
	}
	// An explicit revision is still available.
	if err := env.pull("acme/tiny@" + second); err != nil {
		t.Errorf("explicit revision: %v", err)
	}
	if len(env.downloaded) != 3 {
		t.Errorf("downloads = %d", len(env.downloaded))
	}
}

func TestPullFollowsDescendantsAcrossPages(t *testing.T) {
	env := newHubEnv(t)
	env.publish(t, "rev 0")
	if err := env.pull("acme/tiny"); err != nil {
		t.Fatal(err)
	}
	old := hubHistoryPage
	hubHistoryPage = 2
	t.Cleanup(func() { hubHistoryPage = old })
	var ids []string
	for i := 1; i <= 5; i++ {
		ids = append(ids, env.publish(t, fmt.Sprint("rev ", i)))
	}
	if err := env.pull("acme/tiny"); err != nil {
		t.Fatalf("descendant: %v", err)
	}

	// A forged link in the middle of the chain must not pass.
	env.publish(t, "rev 6")
	env.publish(t, "rev 7")
	env.tamper = func(path, body string) string {
		if strings.HasSuffix(path, "/acme/tiny") {
			return strings.ReplaceAll(body, `"parent":"`+ids[4], `"parent":"`+strings.Repeat("0", 64))
		}
		return body
	}
	if err := env.pull("acme/tiny"); err == nil {
		t.Error("tampered chain accepted")
	}
	env.tamper = nil

	// A taken-down revision between the last seen one and the head cannot be
	// verified, so its claimed parent is not trusted.
	tracker.DB.Exec("INSERT INTO blocklist (info_hash, reason, created_at) SELECT info_hash, '', 0 FROM hub_revisions ORDER BY seq DESC LIMIT 1 OFFSET 1")
	if err := env.pull("acme/tiny"); err == nil || !strings.Contains(err.Error(), "taken down") {
		t.Errorf("blocked link: %v", err)
	}
}
