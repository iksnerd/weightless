package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zeebo/bencode"

	wtorrent "weightless/internal/torrent"
)

type dict = map[string]any

// hostileTorrent encodes an info dict with the given entries over a minimal
// one-piece base.
func hostileTorrent(t *testing.T, entries dict) []byte {
	t.Helper()
	info := dict{"piece length": 16384, "pieces": strings.Repeat("x", 20)}
	for k, v := range entries {
		info[k] = v
	}
	data, err := bencode.EncodeBytes(dict{"info": info})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func v1Files(path ...string) dict {
	return dict{"name": "set", "files": []any{dict{"length": 16, "path": path}}}
}

// downloadInto runs Download against a tracker that knows no peers, so only the
// checks made before any data arrives decide the outcome.
func downloadInto(t *testing.T, outDir string, torrentBytes []byte) error {
	t.Helper()
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("d8:intervali1800e5:peers0:e"))
	}))
	t.Cleanup(tracker.Close)
	return Download(context.Background(), DownloadOptions{
		TorrentBytes: torrentBytes,
		AnnounceURL:  tracker.URL + "/announce",
		OutputDir:    outDir,
		OnMetadata:   func([]byte, wtorrent.TorrentMeta) error { return nil },
	})
}

func assertOnlyEntry(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != name {
			t.Errorf("unexpected entry in %s: %s", dir, e.Name())
		}
	}
}

func TestDownloadRejectsPathTraversal(t *testing.T) {
	cases := map[string]dict{
		"name dotdot":        {"name": "..", "length": 16},
		"name dot":           {"name": ".", "length": 16},
		"name empty":         {"name": "", "length": 16},
		"name with slash":    {"name": "../escape", "length": 16},
		"name absolute":      {"name": "/tmp/escape", "length": 16},
		"name backslash":     {"name": `..\escape`, "length": 16},
		"file dotdot":        v1Files("..", "escape"),
		"file nested dotdot": v1Files("sub", "..", "..", "escape"),
		"file empty":         v1Files(""),
		"file separator":     v1Files("sub/../../escape"),
		// A benign v1 list must not vouch for the v2 file tree, which is what
		// gets stored.
		"v2 tree behind benign v1 list": {
			"name":         "set",
			"files":        []any{dict{"length": 16, "path": []string{"ok"}}},
			"meta version": 2,
			"file tree": dict{
				"..": dict{"escape": dict{"": dict{"length": 16, "pieces root": strings.Repeat("r", 32)}}},
			},
		},
	}
	for label, entries := range cases {
		t.Run(label, func(t *testing.T) {
			parent := t.TempDir()
			outDir := filepath.Join(parent, "download")
			err := downloadInto(t, outDir, hostileTorrent(t, entries))
			if err == nil || strings.Contains(err.Error(), "no peers found") {
				t.Fatalf("expected the torrent to be rejected, got %v", err)
			}
			assertOnlyEntry(t, parent, "download")
			assertOnlyEntry(t, outDir, "")
		})
	}
}

// A path with no ".." in it can still leave the output directory through a
// symlink left there by something else.
func TestDownloadRejectsSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on windows")
	}
	cases := []struct {
		label, link, targetName string
		entries                 dict
	}{
		{"directory", "shared", "", v1Files("shared", "evil.dat")},
		{"file", "evil.dat", "victim", dict{"name": "evil.dat", "length": 16}},
		{"part file", "evil.dat.part", "victim", dict{"name": "evil.dat", "length": 16}},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			outside := t.TempDir()
			victim := filepath.Join(outside, "victim")
			if err := os.WriteFile(victim, []byte("untouched"), 0644); err != nil {
				t.Fatal(err)
			}
			outDir := t.TempDir()
			if err := os.Symlink(filepath.Join(outside, c.targetName), filepath.Join(outDir, c.link)); err != nil {
				t.Fatal(err)
			}

			err := downloadInto(t, outDir, hostileTorrent(t, c.entries))
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("expected a symlink error, got %v", err)
			}
			assertOnlyEntry(t, outside, "victim")
			if got, _ := os.ReadFile(victim); string(got) != "untouched" {
				t.Errorf("file outside the output directory changed: %q", got)
			}
		})
	}
}
