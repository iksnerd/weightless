package client

import (
	"context"
	"fmt"
	"log"
	"path/filepath"

	"github.com/anacrolix/torrent/metainfo"
)

// SeedOptions configures Seed.
type SeedOptions struct {
	TorrentBytes []byte
	// DataPath is the file of a single-file torrent, or the directory holding
	// the files of a multi-file one.
	DataPath    string
	AnnounceURL string
}

// Seed serves existing data until ctx is cancelled. It never changes the data:
// anything missing, of the wrong size or failing verification is an error.
func Seed(ctx context.Context, opts SeedOptions) error {
	spec, _, infoHash, err := torrentSpec(DownloadOptions{TorrentBytes: opts.TorrentBytes})
	if err != nil {
		return err
	}
	spec.DeferStorageOpen = true
	spec.DisableInitialPieceCheck = true
	spec.DisallowDataDownload = true

	parsed, err := (&metainfo.MetaInfo{InfoBytes: spec.InfoBytes}).UnmarshalInfo()
	if err != nil {
		return fmt.Errorf("unmarshal info: %w", err)
	}
	info := &parsed
	if err := checkPaths(info); err != nil {
		return fmt.Errorf("unsafe torrent: %w", err)
	}

	dataPath, err := filepath.Abs(opts.DataPath)
	if err != nil {
		return fmt.Errorf("resolve data path: %w", err)
	}
	dir, singleName := dataPath, ""
	if !info.IsDir() {
		dir, singleName = filepath.Split(dataPath)
	}
	if err := checkDataFiles(info, dir, singleName); err != nil {
		return err
	}

	store := newFileStorage(dir, singleName, false)
	defer store.Close()
	peerID := GeneratePeerID()
	cl, err := newPeerClient(peerID, true, store)
	if err != nil {
		return err
	}
	defer cl.Close()

	t, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return fmt.Errorf("add torrent: %w", err)
	}
	if err := t.OpenStorage(ctx, nil); err != nil {
		return err
	}
	log.Printf("Verifying %s...", dataPath)
	if err := t.VerifyDataContext(ctx); err != nil {
		return fmt.Errorf("verify data: %w", err)
	}
	if missing := t.BytesMissing(); missing > 0 {
		return fmt.Errorf("data does not match the torrent: %d bytes fail verification", missing)
	}

	swarm := &member{client: cl, torrent: t, announceURL: opts.AnnounceURL, infoHash: infoHash, peerID: peerID}
	if _, err := swarm.announce(ctx, EventStarted); err != nil {
		return fmt.Errorf("announce: %w", err)
	}
	defer swarm.leave()
	swarm.seed(ctx)
	return nil
}
