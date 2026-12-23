package client

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	infohash_v2 "github.com/anacrolix/torrent/types/infohash-v2"

	wtorrent "weightless/internal/torrent"
)

const (
	// stallTimeout is how long a download may go without metadata or new data
	// before it is given up. Running it again resumes.
	stallTimeout     = 2 * time.Minute
	progressInterval = 5 * time.Second
)

// DownloadOptions configures Download.
type DownloadOptions struct {
	Magnet wtorrent.Magnet
	// TorrentBytes is the .torrent already verified against Magnet, or nil to
	// fetch the metadata from peers (BEP 9).
	TorrentBytes []byte
	// WebSeeds are the magnet's ws= URLs, used along with the torrent's own.
	WebSeeds    []string
	AnnounceURL string
	OutputDir   string
	// Owner names whose earlier files in OutputDir may be replaced; empty
	// means only this same torrent's.
	Owner string
	// Seed keeps serving the data after the download until ctx is cancelled.
	Seed bool
	// OnMetadata is called once, before any data is downloaded.
	OnMetadata func(torrentBytes []byte, meta wtorrent.TorrentMeta) error
}

// Download fetches a torrent's data into OutputDir, resuming whatever verified
// data is already there.
func Download(ctx context.Context, opts DownloadOptions) error {
	outDir, err := filepath.Abs(opts.OutputDir)
	if err != nil {
		return fmt.Errorf("resolve output directory: %w", err)
	}
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return fmt.Errorf("create output directory %s: %w", outDir, err)
	}

	spec, webSeeds, infoHash, err := torrentSpec(opts)
	if err != nil {
		return err
	}
	// Storage is opened only once the file names have been checked.
	spec.DeferStorageOpen = true
	// We verify the existing data ourselves, so as not to hash it twice.
	spec.DisableInitialPieceCheck = true

	store := newFileStorage(outDir, "", true)
	defer store.Close()
	peerID := GeneratePeerID()
	cl, err := newPeerClient(peerID, opts.Seed, store)
	if err != nil {
		return err
	}
	defer cl.Close()

	t, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return fmt.Errorf("add torrent: %w", err)
	}
	writeErr := make(chan error, 1)
	t.SetOnWriteChunkError(func(err error) {
		select {
		case writeErr <- err:
		default:
		}
	})

	swarm := &member{client: cl, torrent: t, announceURL: opts.AnnounceURL, infoHash: infoHash, peerID: peerID}
	// Metadata from peers means joining the swarm before we know the size;
	// otherwise we join after verifying, so that "left" is right from the start.
	peerCount := 0
	joined := false
	defer func() {
		if joined {
			swarm.leave()
		}
	}()
	join := func() error {
		if peerCount, err = swarm.announce(ctx, EventStarted); err != nil {
			return fmt.Errorf("announce: %w", err)
		}
		joined = true
		return nil
	}

	torrentBytes := opts.TorrentBytes
	if torrentBytes == nil {
		if err := join(); err != nil {
			return err
		}
		if peerCount == 0 {
			return fmt.Errorf("no peers available to fetch metadata from")
		}
		torrentBytes, err = metadataFromPeers(ctx, t, opts)
		if err != nil {
			return err
		}
	}

	if err := checkPaths(t.Info()); err != nil {
		return fmt.Errorf("unsafe torrent: %w", err)
	}
	if err := checkReserved(t.Info()); err != nil {
		return fmt.Errorf("unsafe torrent: %w", err)
	}
	owner := opts.Owner
	if owner == "" {
		owner = fmt.Sprintf("%x", infoHash)
	}
	if err := claim(t.Info(), outDir, owner); err != nil {
		return err
	}
	if err := t.OpenStorage(ctx, nil); err != nil {
		return err
	}
	if err := opts.OnMetadata(torrentBytes, summarize(t.Info())); err != nil {
		return err
	}

	log.Printf("Verifying data already in %s...", outDir)
	if err := t.VerifyDataContext(ctx); err != nil {
		return fmt.Errorf("verify existing data: %w", err)
	}
	wasIncomplete := t.BytesMissing() > 0

	if !joined {
		if err := join(); err != nil {
			return err
		}
	}
	// Added only now, so that nothing is requested before verification.
	webSeeds = append(webSeeds, opts.WebSeeds...)
	t.AddWebSeeds(webSeeds)

	if wasIncomplete {
		if peerCount == 0 && len(webSeeds) == 0 {
			return fmt.Errorf("no peers found")
		}
		log.Printf("Downloading with %d peers and %d web seeds.", peerCount, len(webSeeds))
		t.DownloadAll()
		if err := waitComplete(ctx, swarm, writeErr); err != nil {
			return err
		}
		swarm.bestEffort(EventCompleted)
	}
	fmt.Printf("\nSuccess! Downloaded %s to %s\n", t.Info().BestName(), outDir)

	if opts.Seed {
		swarm.seed(ctx)
	}
	return nil
}

// torrentSpec describes the torrent to the engine, and picks the info hash to
// announce under: the v1 hash when there is one, as v1 peers know no other.
// Trackers and other sources named by the torrent are left out; the only
// tracker contacted is opts.AnnounceURL.
func torrentSpec(opts DownloadOptions) (spec *torrent.TorrentSpec, webSeeds []string, infoHash string, err error) {
	spec = &torrent.TorrentSpec{}
	if opts.TorrentBytes != nil {
		mi, full, err := loadTorrent(opts.TorrentBytes)
		if err != nil {
			return nil, nil, "", err
		}
		spec.AddTorrentOpts = full.AddTorrentOpts
		spec.PieceLayers = full.PieceLayers
		webSeeds = mi.UrlList
	} else {
		if opts.Magnet.InfoHashV1 != "" {
			if err := spec.InfoHash.FromHexString(opts.Magnet.InfoHashV1); err != nil {
				return nil, nil, "", fmt.Errorf("invalid v1 info hash: %w", err)
			}
		}
		if opts.Magnet.InfoHashV2 != "" {
			var v2 infohash_v2.T
			if err := v2.FromHexString(opts.Magnet.InfoHashV2); err != nil {
				return nil, nil, "", fmt.Errorf("invalid v2 info hash: %w", err)
			}
			spec.InfoHashV2.Set(v2)
		}
	}

	switch {
	case !spec.InfoHash.IsZero():
		infoHash = string(spec.InfoHash.Bytes())
	case spec.InfoHashV2.Ok:
		infoHash = string(spec.InfoHashV2.Value[:])
	default:
		return nil, nil, "", fmt.Errorf("torrent has no info hash")
	}
	return spec, webSeeds, infoHash, nil
}

// loadTorrent parses a .torrent, running our structural validator first.
func loadTorrent(torrentBytes []byte) (*metainfo.MetaInfo, *torrent.TorrentSpec, error) {
	if _, err := wtorrent.Parse(torrentBytes); err != nil {
		return nil, nil, fmt.Errorf("parse torrent: %w", err)
	}
	mi, err := metainfo.Load(bytes.NewReader(torrentBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("load torrent: %w", err)
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		return nil, nil, fmt.Errorf("load torrent: %w", err)
	}
	return mi, spec, nil
}

// metadataFromPeers waits for the info dictionary (BEP 9) and wraps it into a
// .torrent.
func metadataFromPeers(ctx context.Context, t *torrent.Torrent, opts DownloadOptions) ([]byte, error) {
	select {
	case <-t.GotInfo():
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(stallTimeout):
		return nil, fmt.Errorf("no peer served metadata within %s", stallTimeout)
	}
	infoBytes := t.Metainfo().InfoBytes
	// The engine checks only the hash it was added under.
	if err := wtorrent.VerifyInfoHash(infoBytes, opts.Magnet); err != nil {
		return nil, fmt.Errorf("peer metadata: %w", err)
	}
	if _, err := wtorrent.ParseInfo(infoBytes); err != nil {
		return nil, fmt.Errorf("parse peer metadata: %w", err)
	}
	torrentBytes, err := wtorrent.BuildMetainfo(infoBytes, publicAnnounceURL(opts.AnnounceURL))
	if err != nil {
		return nil, fmt.Errorf("rebuild torrent: %w", err)
	}
	return torrentBytes, nil
}

// publicAnnounceURL drops the passkey that follows "/announce/", for the URL
// written into a .torrent the user may share.
func publicAnnounceURL(announceURL string) string {
	u, err := url.Parse(announceURL)
	if err != nil {
		return ""
	}
	if i := strings.Index(u.Path, "/announce/"); i >= 0 {
		u.Path, u.RawPath = u.Path[:i]+"/announce", ""
	}
	return u.String()
}

// summarize describes the torrent's files as they are stored, without padding.
func summarize(info *metainfo.Info) wtorrent.TorrentMeta {
	meta := wtorrent.TorrentMeta{
		Name:        info.BestName(),
		PieceLength: int(info.PieceLength),
		PieceCount:  info.NumPieces(),
	}
	for _, file := range info.UpvertedFiles() {
		if isPadFile(file) {
			continue
		}
		meta.TotalSize += file.Length
		meta.Files = append(meta.Files, wtorrent.FileEntry{Path: filePath(info, file, ""), Length: file.Length})
	}
	return meta
}

// waitComplete blocks until every piece is verified, printing progress and
// asking the tracker for new peers along the way.
func waitComplete(ctx context.Context, swarm *member, writeErr <-chan error) error {
	t := swarm.torrent
	progress := time.NewTicker(progressInterval)
	defer progress.Stop()
	announce := time.NewTicker(downloadAnnounceInterval)
	defer announce.Stop()

	best, bestAt := t.BytesCompleted(), time.Now()
	for {
		select {
		case <-t.Complete().On():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case err := <-writeErr:
			return fmt.Errorf("write data: %w", err)
		case <-announce.C:
			swarm.refresh(ctx)
		case <-progress.C:
			stats := t.Stats()
			completed := t.BytesCompleted()
			log.Printf("Progress: %d%% (%d/%d pieces verified), %d peers",
				completed*100/max(t.Length(), 1), stats.PiecesComplete, t.NumPieces(), stats.ActivePeers)
			if completed > best {
				best, bestAt = completed, time.Now()
			} else if time.Since(bestAt) > stallTimeout {
				return fmt.Errorf("download stalled: no new data for %s (%d of %d bytes)", stallTimeout, completed, t.Length())
			}
		}
	}
}
