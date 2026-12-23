package client

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
)

const (
	// downloadAnnounceInterval is how often a downloader asks for new peers.
	downloadAnnounceInterval = time.Minute
	// seedAnnounceInterval matches the interval the tracker asks for.
	seedAnnounceInterval = 30 * time.Minute
	// announceGrace bounds the best-effort announces made on the way out.
	announceGrace = 5 * time.Second
)

// newPeerClient starts the BitTorrent engine. Peers come from our own announces
// only: the engine's tracker, DHT and UPnP support stay off, so the passkey in
// the announce URL goes nowhere but the tracker it names.
func newPeerClient(peerID string, seed bool, defaultStorage storage.ClientImpl) (*torrent.Client, error) {
	cfg := torrent.NewDefaultClientConfig()
	cfg.PeerID = peerID
	cfg.Seed = seed
	cfg.DefaultStorage = defaultStorage
	cfg.ListenPort = 0
	cfg.DisableTrackers = true
	cfg.NoDHT = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableUTP = true
	cfg.DisableWebtorrent = true
	cfg.Slogger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("start torrent client: %w", err)
	}
	return cl, nil
}

// member is our presence in one swarm as the tracker sees it.
type member struct {
	client      *torrent.Client
	torrent     *torrent.Torrent
	announceURL string
	infoHash    string // raw bytes: 20 for v1, 32 for v2
	peerID      string
	// Counters as of the last announce the tracker accepted.
	uploaded, downloaded int64
}

func (m *member) options(event string) AnnounceOptions {
	stats := m.torrent.Stats()
	// Until the metadata is known the size isn't either; claiming nothing is
	// left would list us as a seeder.
	left := int64(1)
	if m.torrent.Info() != nil {
		left = m.torrent.BytesMissing()
	}
	return AnnounceOptions{
		InfoHash:   m.infoHash,
		PeerID:     m.peerID,
		Port:       m.client.LocalPort(),
		Uploaded:   stats.BytesWrittenData.Int64(),
		Downloaded: stats.BytesReadUsefulData.Int64(),
		Left:       left,
		Event:      event,
	}
}

// announce reports our counters and connects to the peers the tracker returns,
// reporting how many there were.
func (m *member) announce(ctx context.Context, event string) (int, error) {
	opts := m.options(event)
	addrs, err := Announce(ctx, m.announceURL, opts)
	if err != nil {
		return 0, err
	}
	m.uploaded, m.downloaded = opts.Uploaded, opts.Downloaded

	peers := make([]torrent.PeerInfo, len(addrs))
	for i, addr := range addrs {
		peers[i] = torrent.PeerInfo{Addr: torrent.StringAddr(addr), Source: torrent.PeerSourceTracker}
	}
	m.torrent.AddPeers(peers)
	return len(addrs), nil
}

// refresh is a periodic announce: a failure is only worth a log line, since the
// next one may succeed.
func (m *member) refresh(ctx context.Context) {
	if _, err := m.announce(ctx, ""); err != nil {
		log.Printf("announce failed (will retry): %v", err)
	}
}

// bestEffort announces on a fresh context, so it still happens after the
// caller's has been cancelled.
func (m *member) bestEffort(event string) {
	ctx, cancel := context.WithTimeout(context.Background(), announceGrace)
	defer cancel()
	if _, err := m.announce(ctx, event); err != nil {
		log.Printf("announce event=%s failed (ignored): %v", event, err)
	}
}

// leave removes us from the swarm. The tracker credits no usage from a stopped
// announce, so counters that moved since the last one are reported first.
func (m *member) leave() {
	if now := m.options(""); now.Uploaded != m.uploaded || now.Downloaded != m.downloaded {
		m.bestEffort("")
	}
	m.bestEffort(EventStopped)
}

// seed stays in the swarm until ctx is cancelled.
func (m *member) seed(ctx context.Context) {
	log.Printf("Seeding on port %d. Interrupt to stop.", m.client.LocalPort())
	ticker := time.NewTicker(seedAnnounceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.refresh(ctx)
		}
	}
}
