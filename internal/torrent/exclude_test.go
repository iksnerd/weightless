package torrent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCreateLeavesOutSecretsAndGit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "set")
	for _, name := range []string{"a.bin", ".gitattributes", "environment.yml", ".env", ".ENV.local", "sub/.env", ".git/config", "sub/.git/HEAD", ".wl-download"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Create(CreateOptions{Path: root, AnnounceURL: "http://t/announce"})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := Parse(res.TorrentBytes)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range meta.Files {
		if !strings.HasPrefix(f.Path, ".pad") {
			got = append(got, f.Path)
		}
	}
	slices.Sort(got)
	if want := []string{".gitattributes", "a.bin", "environment.yml"}; !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}
