package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	wtorrent "weightless/internal/torrent"
)

// tryDownload downloads files, served by a web seed, into outDir for owner.
func tryDownload(t *testing.T, outDir, owner string, files map[string][]byte) error {
	t.Helper()
	origin := t.TempDir()
	root := filepath.Join(origin, "set")
	writeFiles(t, root, files)
	server := httptest.NewServer(http.FileServer(http.Dir(origin)))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return Download(ctx, DownloadOptions{
		TorrentBytes: hybridTorrent(t, root),
		WebSeeds:     []string{server.URL + "/"},
		AnnounceURL:  newSwarmTracker(t).URL + "/announce",
		OutputDir:    outDir,
		Owner:        owner,
		OnMetadata:   func([]byte, wtorrent.TorrentMeta) error { return nil },
	})
}

func TestDownloadLeavesOtherFilesAlone(t *testing.T) {
	for label, existing := range map[string]string{"a file": "a.txt", "a partial file's name": "a.txt.part", "a nested file": "sub/b.txt"} {
		t.Run(label, func(t *testing.T) {
			outDir := t.TempDir()
			writeFiles(t, outDir, map[string][]byte{existing: []byte("mine")})
			if err := tryDownload(t, outDir, "acme/tiny", map[string][]byte{"a.txt": []byte("theirs"), "sub/b.txt": []byte("too")}); err == nil {
				t.Fatal("overwrote a file that was already there")
			}
			assertFiles(t, outDir, map[string][]byte{existing: []byte("mine")})
		})
	}
}

func TestDownloadReplacesOnlyItsOwnersFiles(t *testing.T) {
	outDir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tryDownload(t, outDir, "acme/tiny", map[string][]byte{"a.txt": []byte("v1"), "b.txt": []byte("same")}))

	// A later revision of the same repository.
	v2 := map[string][]byte{"a.txt": []byte("v2, longer"), "b.txt": []byte("same")}
	must(tryDownload(t, outDir, "acme/tiny", v2))
	assertFiles(t, outDir, v2)

	// Another repository may add to the folder but not replace.
	must(tryDownload(t, outDir, "evil/other", map[string][]byte{"c.txt": []byte("c"), "d.txt": []byte("d")}))
	if tryDownload(t, outDir, "evil/other", map[string][]byte{"a.txt": []byte("boo"), "c.txt": []byte("c")}) == nil {
		t.Fatal("another repository replaced a file")
	}
	assertFiles(t, outDir, v2)

	// A file the user added stays theirs when a new revision wants its name.
	writeFiles(t, outDir, map[string][]byte{"notes.txt": []byte("mine")})
	if tryDownload(t, outDir, "acme/tiny", map[string][]byte{"a.txt": []byte("v3"), "notes.txt": []byte("theirs")}) == nil {
		t.Fatal("replaced the user's file")
	}
	got, err := os.ReadFile(filepath.Join(outDir, "notes.txt"))
	must(err)
	if string(got) != "mine" {
		t.Fatalf("notes.txt = %q", got)
	}
}

func TestDownloadRejectsReservedNames(t *testing.T) {
	for _, name := range []string{".git/config", "sub/.GIT/hooks", ".wl-download"} {
		outDir := t.TempDir()
		if tryDownload(t, outDir, "acme/tiny", map[string][]byte{name: []byte("x"), "a.txt": []byte("a")}) == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := os.Stat(filepath.Join(outDir, "a.txt")); err == nil {
			t.Errorf("%s: files were written", name)
		}
	}
}
