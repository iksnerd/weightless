package main

// The mirror command: publish a public repository of a model host to the hub,
// with the host as its web seed.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"weightless/internal/hub"
	"weightless/internal/source"
)

type mirrorOpts struct {
	from       string // provider name, see source.Names
	source     string // ORG/NAME on the provider
	ref        string // publisher/name on the hub
	dataset    bool
	revision   string // branch, tag or commit; empty means the default branch
	dir        string // where the files are kept; empty downloads to a temporary directory
	message    string
	endpoint   string // the provider's address, if not its usual one
	keyPath    string
	trackerURL string
	pieceLen   int
}

// runMirror downloads one commit of a repository, checks every file against the
// hashes its host lists and publishes it as a revision.
func runMirror(o mirrorOpts) error {
	src, err := source.Open(o.from, o.endpoint)
	if err != nil {
		return err
	}
	repoType := hub.TypeModel
	if o.dataset {
		repoType = hub.TypeDataset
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

	snapshot, err := src.Resolve(source.Repo{ID: o.source, Dataset: o.dataset}, o.revision)
	if err != nil {
		return err
	}

	license := snapshot.License
	if license == "" {
		license = "not stated"
	}
	fmt.Printf("Mirroring %s at %s\nLicense: %s\n", snapshot.Page, snapshot.Commit, license)
	if snapshot.License == "" || snapshot.License == "unknown" || strings.HasPrefix(snapshot.License, "other") {
		fmt.Fprintln(os.Stderr, "Warning: check that you may redistribute this repository; its license is not a known one.")
	}
	// The license goes with the revision, where whoever pulls it sees it.
	if o.message == "" {
		o.message = fmt.Sprintf("Mirror of %s at %s", snapshot.Page, snapshot.Commit)
	}
	o.message += "\nLicense: " + license
	if len(o.message) > hub.MaxMessageLen {
		return fmt.Errorf("--message is too long: with the license it exceeds %d bytes", hub.MaxMessageLen)
	}

	dir := o.dir
	if dir == "" {
		if dir, err = os.MkdirTemp("", "wl-mirror-*"); err != nil {
			return err
		}
		defer os.RemoveAll(dir)
	}
	err = snapshot.Download(dir, func(n int, f source.File) {
		fmt.Printf("Downloading %d/%d %s (%s)\n", n, len(snapshot.Files), f.Path, formatBytes(f.Size))
	})
	if err != nil {
		return err
	}

	// Naming the torrent after the commit makes the web seed URLs those of the
	// files.
	_, err = runPublish(publishOpts{
		path:        dir,
		ref:         o.ref,
		repoType:    repoType,
		message:     o.message,
		keyPath:     o.keyPath,
		trackerURL:  o.trackerURL,
		pieceLen:    o.pieceLen,
		name:        snapshot.Commit,
		webSeeds:    []string{snapshot.WebSeed()},
		torrentFile: repo + ".torrent",
	})
	return err
}
