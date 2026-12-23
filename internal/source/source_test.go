package source

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var sha = strings.Repeat("a", 40)

func open(t *testing.T, name string, handler http.HandlerFunc) *Source {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	src, err := Open(name, ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// hasty makes retries immediate for the duration of a test.
func hasty(t *testing.T) {
	t.Helper()
	delay, stall := retryDelay, stallTimeout
	retryDelay, stallTimeout = time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { retryDelay, stallTimeout = delay, stall })
}

// modelScopeTree serves a model the way ModelScope does: a listing stops
// silently at 3000 entries.
func modelScopeTree(files []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reply := func(data any) { json.NewEncoder(w).Encode(map[string]any{"Code": 200, "Data": data}) }
		switch {
		case strings.HasSuffix(r.URL.Path, "/commits"):
			reply(map[string]any{"Commit": []map[string]any{{"Id": sha}}})
		case strings.HasSuffix(r.URL.Path, "/repo/files"):
			root, recursive := r.URL.Query().Get("Root"), r.URL.Query().Get("Recursive") == "True"
			var entries []map[string]any
			dirs := map[string]bool{}
			add := func(p, kind string) {
				entries = append(entries, map[string]any{"Path": p, "Type": kind, "Size": 1, "Sha256": "x"})
			}
			for _, f := range files {
				rest := f
				if root != "" {
					var under bool
					if rest, under = strings.CutPrefix(f, root+"/"); !under {
						continue
					}
				}
				parts := strings.Split(rest, "/")
				for i := 1; i < len(parts); i++ {
					dir := path.Join(root, strings.Join(parts[:i], "/"))
					if !dirs[dir] && (recursive || i == 1) {
						dirs[dir] = true
						add(dir, "tree")
					}
				}
				if recursive || len(parts) == 1 {
					add(f, "blob")
				}
			}
			reply(map[string]any{"Files": entries[:min(len(entries), 3000)]})
		default:
			http.NotFound(w, r)
		}
	}
}

func TestModelScopeListsPastItsCap(t *testing.T) {
	files := []string{"README.md"}
	for i := range 2000 {
		files = append(files, fmt.Sprintf("a/%d", i), fmt.Sprintf("b/deep/%d", i))
	}
	snapshot, err := open(t, "modelscope", modelScopeTree(files)).Resolve(Repo{ID: "org/repo"}, "")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(snapshot.Files))
	for i, f := range snapshot.Files {
		got[i] = f.Path
	}
	slices.Sort(got)
	slices.Sort(files)
	if !slices.Equal(got, files) {
		t.Errorf("listed %d files, want %d", len(got), len(files))
	}

	// One directory that long cannot be listed, so nothing partial is returned.
	flat := make([]string, 3001)
	for i := range flat {
		flat[i] = fmt.Sprintf("d/%d", i)
	}
	if _, err := open(t, "modelscope", modelScopeTree(flat)).Resolve(Repo{ID: "org/repo"}, ""); err == nil {
		t.Error("returned a partial list")
	}
}

func huggingFaceInfo(info map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"sha": sha, "siblings": []map[string]any{{"rfilename": "a", "size": 1, "blobId": "x"}}}
		for k, v := range info {
			body[k] = v
		}
		json.NewEncoder(w).Encode(body)
	}
}

func TestResolveRefusesNamesThatOnlyDifferInCase(t *testing.T) {
	for label, names := range map[string][]string{
		"files":         {"Model.bin", "model.bin"},
		"directories":   {"Data/a", "data/b"},
		"file and dir":  {"A", "a/b"},
		"normalisation": {"caf\u00e9", "cafe\u0301"},
	} {
		var siblings []map[string]any
		for _, n := range names {
			siblings = append(siblings, map[string]any{"rfilename": n, "size": 1, "blobId": "x"})
		}
		src := open(t, "huggingface", huggingFaceInfo(map[string]any{"siblings": siblings}))
		if _, err := src.Resolve(Repo{ID: "org/repo"}, ""); err == nil || !strings.Contains(err.Error(), "clash") {
			t.Errorf("%s: %v", label, err)
		}
	}
}

// A renamed or miscased repository is redirected; the web seed must not keep
// the old name.
func TestResolveUsesTheNameTheHostAnswersWith(t *testing.T) {
	src := open(t, "huggingface", huggingFaceInfo(map[string]any{"id": "New-Org/Repo"}))
	snapshot, err := src.Resolve(Repo{ID: "old/repo"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(snapshot.WebSeed(), "/New-Org/Repo/resolve/") {
		t.Errorf("web seed %s", snapshot.WebSeed())
	}

	src = open(t, "huggingface", huggingFaceInfo(map[string]any{"id": "../evil"}))
	if _, err := src.Resolve(Repo{ID: "old/repo"}, ""); err == nil {
		t.Error("accepted an unsafe name from the host")
	}
}

func TestHuggingFaceLicence(t *testing.T) {
	for label, tc := range map[string]struct {
		card any
		want string
	}{
		"one":     {map[string]any{"license": "apache-2.0"}, "apache-2.0"},
		"several": {map[string]any{"license": []string{"mit", "cc-by-4.0"}}, "mit, cc-by-4.0"},
		"named":   {map[string]any{"license": "other", "license_name": "llama3"}, "other (llama3)"},
		"none":    {map[string]any{}, ""},
		"no card": {nil, ""},
		"hostile": {map[string]any{"license": "mit\x1b[2J\n" + strings.Repeat("x", 500)}, "mit[2J" + strings.Repeat("x", 94)},
	} {
		src := open(t, "huggingface", huggingFaceInfo(map[string]any{"cardData": tc.card}))
		snapshot, err := src.Resolve(Repo{ID: "org/repo"}, "")
		if err != nil || snapshot.License != tc.want {
			t.Errorf("%s: %q, %v; want %q", label, snapshot.License, err, tc.want)
		}
	}
}

func TestModelScopeLicenceAndGate(t *testing.T) {
	serve := func(detail map[string]any) *Source {
		listing := modelScopeTree([]string{"a"})
		return open(t, "modelscope", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/openapi/v1/models/org/repo" {
				listing(w, r)
				return
			}
			if detail == nil {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true, "data": detail})
		})
	}
	resolve := func(detail map[string]any) (Snapshot, error) {
		return serve(detail).Resolve(Repo{ID: "org/repo"}, "")
	}

	if s, err := resolve(map[string]any{"license": "Apache License 2.0"}); err != nil || s.License != "Apache License 2.0" {
		t.Errorf("licence %q, %v", s.License, err)
	}
	// The details are extra: a mirror does not fail for want of them.
	if s, err := resolve(nil); err != nil || s.License != "unknown" {
		t.Errorf("lookup failed: %q, %v", s.License, err)
	}
	if _, err := resolve(map[string]any{"gated": true}); err == nil || !strings.Contains(err.Error(), "gated") {
		t.Errorf("gated: %v", err)
	}
}

func TestResolveRetriesWhatMayPass(t *testing.T) {
	hasty(t)
	for label, tc := range map[string]struct {
		status, failures, requests int
		ok                         bool
	}{
		"rate limited":  {http.StatusTooManyRequests, 2, 3, true},
		"unavailable":   {http.StatusServiceUnavailable, 1, 2, true},
		"not found":     {http.StatusNotFound, 1, 1, false},
		"keeps failing": {http.StatusBadGateway, 100, 6, false},
	} {
		requests := 0
		info := huggingFaceInfo(nil)
		src := open(t, "huggingface", func(w http.ResponseWriter, r *http.Request) {
			requests++
			if requests <= tc.failures {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(tc.status)
				return
			}
			info(w, r)
		})
		_, err := src.Resolve(Repo{ID: "org/repo"}, "")
		if (err == nil) != tc.ok || requests != tc.requests {
			t.Errorf("%s: %d requests, %v", label, requests, err)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	for header, want := range map[[2]string]time.Duration{
		{"Retry-After", "7"}:                 7 * time.Second,
		{"Ratelimit", `"api";r=0;t=251`}:     251 * time.Second,
		{"Retry-After", "86400"}:             maxWait,
		{"Ratelimit", `"resolvers";r=3;t=x`}: 0,
	} {
		h := http.Header{}
		h.Set(header[0], header[1])
		if got := askedWait(h); got != want {
			t.Errorf("%v: %v, want %v", header, got, want)
		}
	}
}

func TestDownloadSurvivesABadConnection(t *testing.T) {
	hasty(t)
	content := strings.Repeat("0123456789", 1000)
	const half = 5000
	for label, tc := range map[string]struct {
		first  func(w http.ResponseWriter, r *http.Request) // the first reply
		ranged bool                                         // how the second request asks
	}{
		"dropped": {sendHalf(content, false), true},
		"stalled": {sendHalf(content, true), true},
	} {
		var mu sync.Mutex
		var ranges []string
		src := open(t, "huggingface", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			n := len(ranges)
			mu.Unlock()
			if n == 1 {
				tc.first(w, r)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
		})
		dir := download(t, src, content, label)
		if got, _ := os.ReadFile(filepath.Join(dir, "f")); string(got) != content {
			t.Errorf("%s: %d bytes", label, len(got))
		}
		if want := fmt.Sprintf("bytes=%d-", half); len(ranges) != 2 || ranges[1] != want {
			t.Errorf("%s: ranges %q, want the second to be %q", label, ranges, want)
		}
	}
}

// Some ModelScope files answer a range with 200 and only the range.
func TestDownloadStartsAgainWhenARangeIsNotHonoured(t *testing.T) {
	hasty(t)
	content := strings.Repeat("0123456789", 1000)
	requests := 0
	src := open(t, "huggingface", func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch {
		case requests == 1:
			sendHalf(content, false)(w, r)
		case r.Header.Get("Range") != "":
			w.Write([]byte(content[5000:]))
		default:
			w.Write([]byte(content))
		}
	})
	dir := download(t, src, content, "200 to a range")
	if got, _ := os.ReadFile(filepath.Join(dir, "f")); string(got) != content || requests != 3 {
		t.Errorf("%d bytes after %d requests", len(got), requests)
	}
}

// sendHalf sends half of content, then drops the connection or goes quiet.
func sendHalf(content string, stall bool) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		w.Write([]byte(content[:len(content)/2]))
		w.(http.Flusher).Flush()
		if stall {
			<-r.Context().Done()
		}
		panic(http.ErrAbortHandler)
	}
}

func download(t *testing.T, src *Source, content, label string) string {
	t.Helper()
	dir := t.TempDir()
	snapshot := Snapshot{Commit: sha, Page: src.endpoint + "/org/repo",
		Files: []File{{Path: "f", Size: int64(len(content)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}}}
	if err := snapshot.Download(dir, func(int, File) {}); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	return dir
}
