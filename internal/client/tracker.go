package client

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/zeebo/bencode"

	wbencode "weightless/internal/bencode"
)

// Announce events per BEP 3. An empty Event is a plain periodic announce.
const (
	EventStarted   = "started"
	EventCompleted = "completed"
	EventStopped   = "stopped"
)

// AnnounceOptions carries the per-announce parameters. Uploaded/Downloaded/Left
// are reported to the tracker verbatim; the caller is responsible for keeping
// them honest.
type AnnounceOptions struct {
	InfoHash   string // raw info hash: 20-byte v1 or 32-byte v2 (binary, not hex)
	PeerID     string // 20-byte BEP 20 peer id
	Port       int
	Uploaded   int64
	Downloaded int64
	Left       int64
	Event      string // EventStarted, EventCompleted, EventStopped, or "" for periodic
}

// Announce sends a request to the tracker and returns a list of peer addresses (IP:Port).
func Announce(ctx context.Context, trackerURL string, opts AnnounceOptions) ([]string, error) {
	u, err := url.Parse(trackerURL)
	if err != nil {
		return nil, fmt.Errorf("invalid tracker url: %w", err)
	}

	q := u.Query()
	// Must not be URL encoded by url.Values as it's binary data,
	// but url.Values.Encode() will percent-encode it which is correct for BEP 3
	q.Set("info_hash", opts.InfoHash)
	q.Set("peer_id", opts.PeerID)
	q.Set("port", strconv.Itoa(opts.Port))
	q.Set("uploaded", strconv.FormatInt(opts.Uploaded, 10))
	q.Set("downloaded", strconv.FormatInt(opts.Downloaded, 10))
	q.Set("left", strconv.FormatInt(opts.Left, 10))
	q.Set("compact", "1") // We only support compact peer lists
	if opts.Event != "" {
		q.Set("event", opts.Event)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create tracker request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tracker request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tracker returned status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read tracker response: %w", err)
	}

	if err := wbencode.Validate(data, wbencode.TrackerResponseLimits); err != nil {
		return nil, fmt.Errorf("validate tracker response: %w", err)
	}

	var trackerResponse struct {
		FailureReason string `bencode:"failure reason"`
		Peers         string `bencode:"peers"`
		Peers6        string `bencode:"peers6"`
	}

	if err := bencode.DecodeBytes(data, &trackerResponse); err != nil {
		return nil, fmt.Errorf("decode tracker response: %w", err)
	}

	if trackerResponse.FailureReason != "" {
		return nil, fmt.Errorf("tracker failure: %s", trackerResponse.FailureReason)
	}

	// BEP 3 compact IPv4 (6 bytes/peer) plus BEP 7 compact IPv6 (18 bytes/peer).
	addrs, err := unpackPeers([]byte(trackerResponse.Peers), net.IPv4len)
	if err != nil {
		return nil, err
	}
	addrs6, err := unpackPeers([]byte(trackerResponse.Peers6), net.IPv6len)
	if err != nil {
		return nil, err
	}
	return append(addrs, addrs6...), nil
}

// unpackPeers parses a compact peer list: ipLen address bytes (4 for IPv4,
// 16 for IPv6) followed by a 2-byte big-endian port, per peer.
func unpackPeers(peers []byte, ipLen int) ([]string, error) {
	peerSize := ipLen + 2
	if len(peers)%peerSize != 0 {
		return nil, fmt.Errorf("invalid peers string length: %d", len(peers))
	}

	numPeers := len(peers) / peerSize
	addrs := make([]string, numPeers)

	for i := 0; i < numPeers; i++ {
		offset := i * peerSize
		ip := net.IP(peers[offset : offset+ipLen])
		port := binary.BigEndian.Uint16(peers[offset+ipLen : offset+peerSize])
		addrs[i] = net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
	}

	return addrs, nil
}

// GeneratePeerID returns a fresh 20-byte BEP 20 peer id ("-WL0020-" + 12
// random alphanumerics).
func GeneratePeerID() string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	// crypto/rand so two clients started in the same instant don't collide.
	if _, err := rand.Read(b); err != nil {
		// rand.Read never returns an error on supported platforms, but fall
		// back to a fixed-but-valid suffix rather than panicking.
		return "-WL0020-aaaaaaaaaaaa"
	}
	for i := range b {
		b[i] = charset[int(b[i])%len(charset)]
	}
	return "-WL0020-" + string(b)
}
