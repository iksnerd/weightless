package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"weightless/internal/hub"
)

const fakeSHA = "f171d7baecaf37b5da5a3616d8833b9969753535"

// fakeSource serves one repository the way a model host does.
type fakeSource struct {
	from    string
	url     string
	files   map[string]string
	gated   any
	corrupt string // a file served with other bytes of the same length
	fetched atomic.Int32
}

func newFakeSource(t *testing.T, from string, dataset bool, files map[string]string) *fakeSource {
	t.Helper()
	f := &fakeSource{from: from, files: files, gated: false}
	mux := http.NewServeMux()
	var web string
	switch from {
	case "huggingface":
		web = f.huggingFace(mux, dataset)
	case "modelscope":
		web = f.modelScope(mux, dataset)
	}
	mux.HandleFunc("GET "+web+"/resolve/"+fakeSHA+"/{name...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		content, ok := f.files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.fetched.Add(1)
		if name == f.corrupt {
			content = strings.Repeat("x", len(content))
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	f.url = ts.URL
	return f
}

// huggingFace lists large files by SHA-256 and the others by git blob ID.
func (f *fakeSource) huggingFace(mux *http.ServeMux, dataset bool) (web string) {
	api, web := "/api/models/", "/org/repo"
	if dataset {
		api, web = "/api/datasets/", "/datasets/org/repo"
	}
	mux.HandleFunc("GET "+api+"org/repo/revision/main", func(w http.ResponseWriter, r *http.Request) {
		var siblings []map[string]any
		for name, content := range f.files {
			s := map[string]any{"rfilename": name, "size": len(content)}
			if strings.HasSuffix(name, ".bin") {
				s["lfs"] = map[string]any{"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
			} else {
				s["blobId"] = fmt.Sprintf("%x", sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(content), content)))
			}
			siblings = append(siblings, s)
		}
		json.NewEncoder(w).Encode(map[string]any{"sha": fakeSHA, "gated": f.gated, "siblings": siblings,
			"cardData": map[string]any{"license": "apache-2.0"}})
	})
	return web
}

// modelScope resolves a branch to a commit, lists directories among the files
// and pages a dataset's listing.
func (f *fakeSource) modelScope(mux *http.ServeMux, dataset bool) (web string) {
	kind, listing := "models", "files"
	if dataset {
		kind, listing = "datasets", "tree"
	}
	api := "/api/v1/" + kind + "/org/repo"
	mux.HandleFunc("GET /openapi/v1/"+kind+"/org/repo", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"license": "apache-2.0"}})
	})
	reply := func(w http.ResponseWriter, data any) {
		// Dataset replies carry no Success field, only Code.
		body := map[string]any{"Code": 200, "Data": data}
		if !dataset {
			body["Success"] = true
		}
		json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("GET "+api+"/commits", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Ref") != "master" {
			reply(w, map[string]any{"Commit": nil})
			return
		}
		reply(w, map[string]any{"Commit": []map[string]any{{"Id": fakeSHA}}})
	})
	mux.HandleFunc("GET "+api+"/repo/"+listing, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Revision") != fakeSHA {
			http.Error(w, "not the pinned commit", http.StatusBadRequest)
			return
		}
		entries := []map[string]any{{"Path": "dir", "Type": "tree", "Size": 0}}
		for _, name := range slices.Sorted(maps.Keys(f.files)) {
			content := f.files[name]
			entries = append(entries, map[string]any{"Path": name, "Type": "blob", "Size": len(content),
				"Sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(content)))})
		}
		total := len(entries)
		if dataset { // two to a page, however many are asked for
			page, _ := strconv.Atoi(r.URL.Query().Get("PageNumber"))
			from := min((page-1)*2, total)
			entries = entries[from:min(from+2, total)]
		}
		reply(w, map[string]any{"Files": entries, "TotalCount": total})
	})
	return "/" + kind + "/org/repo"
}

func (e *hubEnv) mirror(src *fakeSource, change ...func(*mirrorOpts)) error {
	o := mirrorOpts{from: src.from, source: "org/repo", ref: "acme/tiny",
		endpoint: src.url, trackerURL: e.url, keyPath: e.key}
	for _, c := range change {
		c(&o)
	}
	return runMirror(o)
}

var providers = []string{"huggingface", "modelscope"}

func TestMirrorThenPullFromTheWebSeed(t *testing.T) {
	for label, tc := range map[string]struct {
		dataset bool
		files   map[string]string
	}{
		"model":       {false, map[string]string{"config.json": "{}", "onnx/a b+c.bin": strings.Repeat("w", 300_000), "empty.txt": ""}},
		"dataset":     {true, map[string]string{"README.md": "hi", "data/train.bin": strings.Repeat("d", 1000), "data/x.csv": "1,2", "z": "z"}},
		"single file": {false, map[string]string{"model.bin": strings.Repeat("m", 1000)}},
	} {
		for _, from := range providers {
			t.Run(from+" "+label, func(t *testing.T) {
				download := hubDownload // the real path, which newHubEnv replaces
				env := newHubEnv(t)
				hubDownload = download
				src := newFakeSource(t, from, tc.dataset, tc.files)

				if err := env.mirror(src, func(o *mirrorOpts) { o.dataset = tc.dataset }); err != nil {
					t.Fatalf("mirror: %v", err)
				}
				// Nobody seeds, so every byte has to come from the web seed.
				if err := env.pull("acme/tiny"); err != nil {
					t.Fatalf("pull: %v", err)
				}
				var repo hub.Repo
				if err := hubRequest("GET", repoURL(env.url, "acme", "tiny"), nil, http.StatusOK, &repo); err != nil {
					t.Fatal(err)
				}
				if msg := repo.History[0].Message; !strings.HasSuffix(msg, "\nLicense: apache-2.0") {
					t.Errorf("message %q", msg)
				}
				for name, want := range tc.files {
					got, err := os.ReadFile(filepath.Join("out", name))
					if err != nil || string(got) != want {
						t.Errorf("%s: %d bytes, %v; want %d bytes", name, len(got), err, len(want))
					}
				}
			})
		}
	}
}

func TestMirrorRefuses(t *testing.T) {
	good := map[string]string{"config.json": "{}", "model.bin": "weights"}
	type refusal struct {
		files   map[string]string
		corrupt string
		change  func(*fakeSource, *mirrorOpts)
		want    string
	}
	shared := map[string]refusal{
		"bad large file":   {files: good, corrupt: "model.bin", want: "does not match"},
		"bad small file":   {files: good, corrupt: "config.json", want: "does not match"},
		"path traversal":   {files: map[string]string{"../escape": "x"}, want: "unsafe file name"},
		"absolute path":    {files: map[string]string{"/tmp/escape": "x"}, want: "unsafe file name"},
		"padding path":     {files: map[string]string{".pad/1": "x"}, want: "unsafe file name"},
		"unknown revision": {files: good, change: func(_ *fakeSource, o *mirrorOpts) { o.revision = "nope" }, want: "nope"},
		"bad repository":   {files: good, change: func(_ *fakeSource, o *mirrorOpts) { o.source = "../x" }, want: "such as org/name"},
	}
	run := func(from, label string, tc refusal) {
		t.Run(from+" "+label, func(t *testing.T) {
			env := newHubEnv(t)
			src := newFakeSource(t, from, false, tc.files)
			src.corrupt = tc.corrupt

			err := env.mirror(src, func(o *mirrorOpts) {
				if tc.change != nil {
					tc.change(src, o)
				}
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("mirror: %v, want %q", err, tc.want)
			}
			if err := env.pull("acme/tiny"); err == nil {
				t.Fatal("something was published")
			}
		})
	}
	for _, from := range providers {
		for label, tc := range shared {
			run(from, label, tc)
		}
	}
	run("huggingface", "gated repository", refusal{files: good, want: "gated",
		change: func(s *fakeSource, _ *mirrorOpts) { s.gated = "manual" }})

	env := newHubEnv(t)
	err := env.mirror(&fakeSource{from: "kaggle"})
	if err == nil || !strings.Contains(err.Error(), "huggingface, modelscope") {
		t.Errorf("unknown provider: %v", err)
	}
}

// Kept files are not fetched again, and nothing else may slip into the torrent.
func TestMirrorDir(t *testing.T) {
	env := newHubEnv(t)
	src := newFakeSource(t, "huggingface", false, map[string]string{"config.json": "{}", "model.bin": "weights"})
	keep := func(o *mirrorOpts) { o.dir = "kept" }

	if err := env.mirror(src, keep); err != nil {
		t.Fatal(err)
	}
	if err := env.mirror(src, keep); err != nil {
		t.Fatal(err)
	}
	if n := src.fetched.Load(); n != 2 {
		t.Errorf("fetched %d files, want 2", n)
	}

	stray := filepath.Join("kept", ".cache")
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.mirror(src, keep); err == nil || !strings.Contains(err.Error(), ".cache") {
		t.Fatalf("mirror with a stray file: %v", err)
	}
	if _, err := fs.Stat(os.DirFS("kept"), "model.bin"); err != nil {
		t.Error(err)
	}
}
