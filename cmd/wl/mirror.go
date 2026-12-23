package main

// The mirror command: publish a public Hugging Face repository to the hub, with
// Hugging Face as its web seed.

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"weightless/internal/hub"
)

const defaultHFEndpoint = "https://huggingface.co"

// maxHFListing bounds the file list of one repository.
const maxHFListing = 32 << 20

// hfRepoID is NAME or ORG/NAME. No segment can start with a dot, so none can
// climb out of the URL path it is put in.
var hfRepoID = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)?$`)

// hfClient has no overall timeout: model files take as long as they take.
var hfClient = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = time.Minute
	return t
}()}

type mirrorOpts struct {
	source     string // ORG/NAME on Hugging Face
	ref        string // publisher/name on the hub
	dataset    bool
	revision   string // branch, tag or commit on Hugging Face
	dir        string // where the files are kept; empty downloads to a temporary directory
	message    string
	endpoint   string
	keyPath    string
	trackerURL string
	pieceLen   int
}

type hfFile struct {
	Name   string `json:"rfilename"`
	Size   int64  `json:"size"`
	BlobID string `json:"blobId"`
	LFS    *struct {
		SHA256 string `json:"sha256"`
	} `json:"lfs"`
}

type hfRepo struct {
	SHA     string   `json:"sha"`
	Private bool     `json:"private"`
	Gated   any      `json:"gated"` // false, "auto" or "manual"
	Files   []hfFile `json:"siblings"`
}

// runMirror downloads one commit of a Hugging Face repository, checks every file
// against the hashes Hugging Face lists and publishes it as a revision.
func runMirror(o mirrorOpts) error {
	if !hfRepoID.MatchString(o.source) {
		return fmt.Errorf("source must be a Hugging Face repository such as org/name, got %q", o.source)
	}
	repoType, prefix := hub.TypeModel, ""
	if o.dataset {
		repoType, prefix = hub.TypeDataset, "datasets/"
	}

	// Check what publishing needs before downloading what may be many GB.
	publisher, repo, rev, err := hub.ParseRef(o.ref)
	if err != nil {
		return err
	}
	if rev != "" {
		return errors.New("mirror takes publisher/name, without @revision")
	}
	if _, err := loadKey(o.keyPath); err != nil {
		return err
	}
	var current hub.Repo
	err = hubRequest("GET", repoURL(o.trackerURL, publisher, repo)+"?limit=1", nil, http.StatusOK, &current)
	switch {
	case errors.Is(err, errNotFound):
	case err != nil:
		return err
	case current.Type != repoType:
		return fmt.Errorf("%s is a %s repository, not a %s", o.ref, current.Type, repoType)
	}

	endpoint := strings.TrimRight(o.endpoint, "/")
	info, err := hfInfo(endpoint, o)
	if err != nil {
		return err
	}
	base := endpoint + "/" + prefix + o.source + "/resolve/"

	dir := o.dir
	if dir == "" {
		if dir, err = os.MkdirTemp("", "wl-mirror-*"); err != nil {
			return err
		}
		defer os.RemoveAll(dir)
	}
	if err := hfDownload(base+info.SHA+"/", dir, info.Files); err != nil {
		return err
	}

	if o.message == "" {
		o.message = fmt.Sprintf("Mirror of %s/%s%s at %s", endpoint, prefix, o.source, info.SHA)
	}
	// A web seed client asks for base + torrent name + file path, so naming
	// the torrent after the commit makes those the URLs of the files.
	_, err = runPublish(publishOpts{
		path:        dir,
		ref:         o.ref,
		repoType:    repoType,
		message:     o.message,
		keyPath:     o.keyPath,
		trackerURL:  o.trackerURL,
		pieceLen:    o.pieceLen,
		name:        info.SHA,
		webSeeds:    []string{base},
		torrentFile: repo + ".torrent",
	})
	return err
}

// hfInfo lists the files of the requested revision and refuses what a web seed
// could not serve or a torrent should not hold.
func hfInfo(endpoint string, o mirrorOpts) (hfRepo, error) {
	kind := "models"
	if o.dataset {
		kind = "datasets"
	}
	var info hfRepo
	resp, err := hfGet(endpoint + "/api/" + kind + "/" + o.source + "/revision/" + url.PathEscape(o.revision) + "?blobs=true")
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxHFListing)).Decode(&info); err != nil {
		return info, fmt.Errorf("decode the file list: %w", err)
	}

	// The web seed is fetched without a token.
	if info.Private || (info.Gated != nil && info.Gated != false) {
		return info, fmt.Errorf("%s is private or gated, so others could not fetch it from Hugging Face", o.source)
	}
	if !hub.IsHex(info.SHA, 2*sha1.Size) {
		return info, fmt.Errorf("unexpected commit ID %q", info.SHA)
	}
	if len(info.Files) == 0 {
		return info, fmt.Errorf("%s has no files", o.source)
	}
	for _, f := range info.Files {
		first, _, _ := strings.Cut(f.Name, "/")
		if !filepath.IsLocal(f.Name) || path.Clean(f.Name) != f.Name || f.Name == "." ||
			strings.ContainsAny(f.Name, "\\\x00") || first == ".pad" {
			return info, fmt.Errorf("unsafe file name %q", f.Name)
		}
	}
	return info, nil
}

func hfGet(target string) (*http.Response, error) {
	resp, err := hfClient.Get(target)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			hint = " (a private, gated or missing repository)"
		}
		return nil, fmt.Errorf("%s returned %d%s", target, resp.StatusCode, hint)
	}
	return resp, nil
}

// hfDownload puts exactly the listed files into dir. Files already there with
// the right content are kept, so an interrupted mirror can be run again.
func hfDownload(base, dir string, files []hfFile) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Root keeps every path, symlinks included, inside dir.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	// Everything in dir ends up in the torrent, so refuse anything else first.
	listed := make(map[string]bool, len(files))
	for _, f := range files {
		listed[f.Name] = true
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !listed[name] || !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a file of this repository; remove it from %s", name, dir)
		}
		return nil
	})
	if err != nil {
		return err
	}

	for i, f := range files {
		if have, err := root.Open(f.Name); err == nil {
			err = verifyHFFile(have, io.Discard, f)
			have.Close()
			if err == nil {
				continue
			}
		}
		fmt.Printf("Downloading %d/%d %s (%s)\n", i+1, len(files), f.Name, formatBytes(f.Size))
		if err := fetchHFFile(root, base, f); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
	}
	return nil
}

func fetchHFFile(root *os.Root, base string, f hfFile) error {
	parts := strings.Split(f.Name, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	resp, err := hfGet(base + strings.Join(parts, "/"))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := root.MkdirAll(path.Dir(f.Name), 0o755); err != nil {
		return err
	}
	out, err := root.Create(f.Name)
	if err != nil {
		return err
	}
	return errors.Join(verifyHFFile(resp.Body, out, f), out.Close())
}

// verifyHFFile copies r to w and fails unless it has the listed size and hash:
// SHA-256 for LFS files, the git blob ID for the rest.
func verifyHFFile(r io.Reader, w io.Writer, f hfFile) error {
	var h hash.Hash
	var want string
	if f.LFS != nil {
		h, want = sha256.New(), f.LFS.SHA256
	} else {
		h, want = sha1.New(), f.BlobID
		fmt.Fprintf(h, "blob %d\x00", f.Size)
	}
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, f.Size+1))
	if err != nil {
		return err
	}
	if n != f.Size || fmt.Sprintf("%x", h.Sum(nil)) != want {
		return errors.New("content does not match the size and hash Hugging Face lists")
	}
	return nil
}
