package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeSHA = "f171d7baecaf37b5da5a3616d8833b9969753535"

// fakeHF serves one repository the way the Hugging Face Hub does.
type fakeHF struct {
	url     string
	files   map[string]string
	gated   any
	corrupt string // a file served with other bytes of the same length
	fetched atomic.Int32
}

func newFakeHF(t *testing.T, dataset bool, files map[string]string) *fakeHF {
	t.Helper()
	f := &fakeHF{files: files, gated: false}
	api, web := "/api/models/", "/"
	if dataset {
		api, web = "/api/datasets/", "/datasets/"
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api+"org/repo/revision/main" {
			var siblings []map[string]any
			for name, content := range f.files {
				s := map[string]any{"rfilename": name, "size": len(content)}
				// Large files carry a SHA-256, the others a git blob ID.
				if strings.HasSuffix(name, ".bin") {
					s["lfs"] = map[string]any{"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
				} else {
					s["blobId"] = fmt.Sprintf("%x", sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(content), content)))
				}
				siblings = append(siblings, s)
			}
			json.NewEncoder(w).Encode(map[string]any{"sha": fakeSHA, "gated": f.gated, "siblings": siblings})
			return
		}
		name, ok := strings.CutPrefix(r.URL.Path, web+"org/repo/resolve/"+fakeSHA+"/")
		content, found := f.files[name]
		if !ok || !found {
			http.NotFound(w, r)
			return
		}
		f.fetched.Add(1)
		if name == f.corrupt {
			content = strings.Repeat("x", len(content))
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	}))
	t.Cleanup(ts.Close)
	f.url = ts.URL
	return f
}

func (e *hubEnv) mirror(hf *fakeHF, change ...func(*mirrorOpts)) error {
	o := mirrorOpts{source: "org/repo", ref: "acme/tiny", revision: "main",
		endpoint: hf.url, trackerURL: e.url, keyPath: e.key}
	for _, c := range change {
		c(&o)
	}
	return runMirror(o)
}

func TestMirrorThenPullFromTheWebSeed(t *testing.T) {
	for label, tc := range map[string]struct {
		dataset bool
		files   map[string]string
	}{
		"model":       {false, map[string]string{"config.json": "{}", "onnx/a b+c.bin": strings.Repeat("w", 300_000), "empty.txt": ""}},
		"dataset":     {true, map[string]string{"README.md": "hi", "data/train.bin": strings.Repeat("d", 1000)}},
		"single file": {false, map[string]string{"model.bin": strings.Repeat("m", 1000)}},
	} {
		t.Run(label, func(t *testing.T) {
			download := hubDownload // the real path, which newHubEnv replaces
			env := newHubEnv(t)
			hubDownload = download
			hf := newFakeHF(t, tc.dataset, tc.files)

			if err := env.mirror(hf, func(o *mirrorOpts) { o.dataset = tc.dataset }); err != nil {
				t.Fatalf("mirror: %v", err)
			}
			// Nobody seeds, so every byte has to come from the web seed.
			if err := env.pull("acme/tiny"); err != nil {
				t.Fatalf("pull: %v", err)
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

func TestMirrorRefuses(t *testing.T) {
	good := map[string]string{"config.json": "{}", "model.bin": "weights"}
	for label, tc := range map[string]struct {
		files   map[string]string
		gated   any
		corrupt string
		want    string
	}{
		"bad LFS content":  {good, false, "model.bin", "does not match"},
		"bad git content":  {good, false, "config.json", "does not match"},
		"gated repository": {good, "manual", "", "gated"},
		"path traversal":   {map[string]string{"../escape": "x"}, false, "", "unsafe file name"},
		"absolute path":    {map[string]string{"/tmp/escape": "x"}, false, "", "unsafe file name"},
		"padding path":     {map[string]string{".pad/1": "x"}, false, "", "unsafe file name"},
	} {
		t.Run(label, func(t *testing.T) {
			env := newHubEnv(t)
			hf := newFakeHF(t, false, tc.files)
			hf.gated, hf.corrupt = tc.gated, tc.corrupt

			err := env.mirror(hf)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("mirror: %v, want %q", err, tc.want)
			}
			if err := env.pull("acme/tiny"); err == nil {
				t.Fatal("something was published")
			}
		})
	}
}

// Kept files are not fetched again, and nothing else may slip into the torrent.
func TestMirrorDir(t *testing.T) {
	env := newHubEnv(t)
	hf := newFakeHF(t, false, map[string]string{"config.json": "{}", "model.bin": "weights"})
	keep := func(o *mirrorOpts) { o.dir = "kept" }

	if err := env.mirror(hf, keep); err != nil {
		t.Fatal(err)
	}
	if err := env.mirror(hf, keep); err != nil {
		t.Fatal(err)
	}
	if n := hf.fetched.Load(); n != 2 {
		t.Errorf("fetched %d files, want 2", n)
	}

	stray := filepath.Join("kept", ".cache")
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.mirror(hf, keep); err == nil || !strings.Contains(err.Error(), ".cache") {
		t.Fatalf("mirror with a stray file: %v", err)
	}
	if _, err := fs.Stat(os.DirFS("kept"), "model.bin"); err != nil {
		t.Error(err)
	}
}
