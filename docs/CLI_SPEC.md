# `wl` CLI — Weightless Torrent Tool

← [Back to the README](../README.md)

A single Go binary that creates, downloads and seeds hybrid BitTorrent v1+v2 torrents, publishes and pulls signed repositories, and registers with the tracker.

```bash
wl version   # prints the build version, commit, and date (set via -ldflags)
```

## `wl create` — Register data

```
wl create [flags] <path>
wl create [flags] --stream <http(s)-url>

Flags:
  --name          Display name for the torrent (default: basename of path,
                  or of the stream URL's path when using --stream).
                  For single-file torrents, info.name in the torrent is always
                  the actual filename — --name affects the registry label,
                  magnet URI dn= param, and output .torrent filename only.
                  For directory torrents, --name sets info.name directly.
  --tracker       Tracker base URL (default: http://localhost:8080)
  --piece-length  Piece size in bytes, power of 2, >= 16384. Omitted or 0:
                  the smallest power of two from 256 KiB to 16 MiB that gives
                  at most 2048 pieces (16 MiB for content over 32 GiB)
  --api-key       API key for authenticated registration
  --user-id       Accepted and ignored: a .torrent never carries a passkey
  --secret        Accepted and ignored, for the same reason
  --private       Disable DHT/PEX (make tracker the sole authority)
  --description   Long description of the content
  --publisher     Publisher or organization name
  --license       License identifier (e.g. MIT, Apache-2.0)
  --category      Registry category (e.g. models, datasets)
  --tags          Comma-separated tags
  --comment       Optional comment stored in the torrent file
  --stream        Torrentify a remote http(s) URL without downloading it to
                  disk — streams the body once to hash it, then carries the
                  origin URL as a BEP 19 web seed. Requires the origin to
                  report Content-Length. Mutually exclusive with <path>.
  --webseed       BEP 19 web seed URL (HTTP origin fallback); repeatable.
                  With --stream, the streamed URL is added automatically.
```

## Examples

```bash
# Create torrent from a single file
wl create --name "Llama-Weights-v4" ./llama-v4.safetensors

# Create torrent with full metadata
wl create --name "ImageNet" \
  --description "ImageNet validation set" \
  --publisher "Stanford" \
  --license "Custom" \
  --category "datasets" \
  --tags "vision,benchmark" \
  ./imagenet-val/

# Torrentify a remote file without downloading it locally — the origin
# serves as a web seed until enough peers seed it directly
wl create --stream "https://example.com/dataset.tar" --name "Example-Dataset"

# Add extra web seed fallbacks to a local build
wl create --name "My-Dataset" --webseed "https://mirror1.example.com/data.tar" ./data.tar
```

## What it Does

1. Walks the file/directory and hashes all content. `.git`, `.env`, `.env.*` and `.wl-download` inside a folder are left out, and each is logged
2. Builds a **hybrid v1+v2 torrent**:
   - **v1**: SHA-1 piece hashes (for Transmission, qBittorrent compatibility)
   - **v2**: 16KiB-block SHA-256 Merkle trees with piece layers (BEP 52)
3. Injects the configured `source` tag into the info dict (brands the hash)
4. Writes `<name>.torrent` to the current directory
5. Registers the hashes and metadata with the tracker's `/api/registry` endpoint (JSON POST). This needs `--api-key`; without it the tracker answers 401, `wl` prints a warning and the `.torrent` is still written
6. Outputs the info hash and magnet link

## Implementation

- **Entry point**: `cmd/wl/main.go`
- **Torrent library**: `internal/torrent/torrent.go` — pure Go, zero-CGO, uses `crypto/sha1`, `crypto/sha256`, and `github.com/zeebo/bencode`
- **Transfers** — `wl get` and `wl seed` use `github.com/anacrolix/torrent` (`internal/client/`); torrent creation does not
- **Zero-CGO** — build with `CGO_ENABLED=0`; with cgo on, the library links its C++ uTP and C SQLite code

---

## `wl get` — Download from the swarm

```
wl get [flags] <magnet-link>

Flags:
  --tracker       Tracker base URL (default: http://localhost:8080, or WL_TRACKER env)
  --output        Output directory (default: current directory)
  --user-id       User ID for passkey auth (or set WL_USER_ID env)
  --secret        Tracker secret for passkey signing (or set TRACKER_SECRET env)
  --seed          Keep seeding after the download until interrupted
```

### Examples

```bash
# Download using a magnet link
wl get "magnet:?xt=urn:btih:abc123...&dn=My-Dataset&tr=http://tracker:8080/announce"

# Download to a specific directory
wl get --output ./downloads "magnet:?xt=urn:btih:abc123..."

# With passkey auth
wl get --tracker https://tracker.example --user-id alice "magnet:?xt=urn:btih:abc123..."
```

### What happens when you run `wl get`

1. Parses the magnet URI — info hashes, tracker URL, display name, web seeds (`ws=`)
2. **Fast path**: fetches the `.torrent` from the tracker's `/api/registry/torrent` API and checks it against the magnet's hashes. Without one, the info dict is fetched from peers (BEP 9)
3. Saves the `.torrent` file to the output directory
4. Hashes any data already there, so only missing or wrong pieces are fetched. A file keeps a `.part` suffix until all of it is verified
5. Announces `started` (before step 3 when metadata has to come from peers) and downloads from peers and web seeds (BEP 19, from `ws=` and the torrent's `url-list`), asking the tracker for new peers every minute
6. Announces `completed` then `stopped` (or just `stopped` on failure or Ctrl-C), reporting the bytes actually transferred. With `--seed` it stays in the swarm until interrupted

A multi-file torrent's files are written directly into `--output`, with no directory named after the torrent. An existing file is never overwritten unless an earlier download wrote it: of the same torrent for `get`, of the same repository for `pull`. That is recorded in `.wl-download` in the folder. Torrents naming a `.git` path or `.wl-download` are refused. BEP 47 padding files are not written. The download fails if the tracker lists no peers and there is no web seed, or if no new data arrives for 2 minutes; running it again resumes.

### Input safety

Metadata is untrusted whether it comes from the registry or from a peer:

- File paths are rejected, before anything is created, if any component is empty, `.`, `..`, absolute, or contains a path separator or NUL.
- A path that passes through a symlink leading outside `--output` is rejected. This is checked once, when the files are opened: a symlink planted during the transfer is not caught.
- The magnet's `dn` (display name) is attacker-controlled too: it names the output `.torrent` file, so it's rejected outright (falling back to the info hash) if it contains a path separator, NUL, or a bare `.`/`..`. That file is written through an `os.Root` rooted at `--output`.
- The only tracker contacted is the one chosen for the announce; other trackers named in a torrent, DHT and UPnP are all off.
- The passkey is added only for the tracker set by `--tracker` or `WL_TRACKER` (same scheme, host, port and path), and the announce URL is then built from that value. A magnet or torrent naming another tracker is followed without it. This applies to `wl seed` too.
- A `.torrent` written by `wl create`, `wl publish` or `wl get` never contains a passkey.
- Web seed URLs come from the magnet or torrent and are fetched as given.

## `wl seed` — Serve existing data

```
wl seed [flags] <torrent-file> <data-path>

Flags:
  --tracker       Tracker base URL, used if the torrent names none
  --user-id       User ID for passkey auth (or set WL_USER_ID env)
  --secret        Tracker secret for passkey signing (or set TRACKER_SECRET env)
```

`<data-path>` is the file of a single-file torrent, or the directory holding the files of a multi-file one. Every file must have the recorded size and pass verification; the data is never modified. The tracker is the torrent's `announce` URL, re-signed when `--user-id` and `--secret` are given. `wl seed` listens on a random port, announces every 30 minutes, and on Ctrl-C reports its final upload count before `stopped`.

---

## `wl keygen`, `wl publish`, `wl mirror`, `wl pull` — Hub repositories

```
wl keygen  [--out FILE]
wl publish [flags] <path> publisher/name
wl mirror  [flags] ORG/REPO publisher/name
wl pull    [flags] publisher/name[@revision]
```

Flags go before the arguments. `<config>` is `WL_CONFIG_DIR`, or `weightless` under the OS user config directory. Publisher names match `^[a-z0-9][a-z0-9-]{1,38}$`; repository names match `^[a-z0-9][a-z0-9._-]{1,95}$` without `..`.

**`keygen`** writes a new Ed25519 private key (hex seed, mode 0600) to `--out` (default `<config>/key`) and prints the public key. It never overwrites a file and never prints the private key. There is no recovery or rotation.

**`publish`** flags: `--tracker`, `--key`, `--type model|dataset` (required for a new repository), `--message` (at most 1024 bytes), `--piece-length` (`--user-id` and `--secret` are accepted and ignored). It reads the repository head, builds the hybrid torrent, writes `<name>.torrent` to the current directory, then signs a revision whose parent is that head and sends both; the hub registers the torrent. No `REGISTRY_KEY` is needed. The torrent must be at most 16 MiB: raise `--piece-length` for large content. If someone else published in between, the hub answers 409: run it again. It does not seed. From a folder, `.git`, `.env`, `.env.*` and `.wl-download` are left out, and each is logged; `wl create` does the same.

**`mirror`** publishes a public Hugging Face or ModelScope repository as a revision, with that host as its web seed, so it can be pulled while nobody seeds. Flags: `--from` (`huggingface`, the default, or `modelscope`), `--dataset` (the source is a dataset), `--revision` (branch, tag or commit; default `main` on Hugging Face, `master` on ModelScope), `--dir` (keep the files; default is a temporary directory that is removed), `--tracker`, `--key`, `--message` (default: the source and commit), `--piece-length`. `HF_ENDPOINT` replaces `https://huggingface.co`, and `MODELSCOPE_ENDPOINT` replaces `https://modelscope.cn`.

It downloads every file of one commit and checks each against the size and hash the host lists (SHA-256, or the git blob ID for Hugging Face files outside LFS), then publishes as `publish` does, writing `<name>.torrent`. The torrent is named after the commit, so that the web seed yields the file URLs: `https://huggingface.co/[datasets/]ORG/REPO/resolve/`, or `https://modelscope.cn/{models|datasets}/ORG/REPO/resolve/`.

- Private and gated repositories are refused: the web seed is fetched without a token.
- The license the repository states is printed and added to the revision message as `License: …` (`not stated` if it states none, `unknown` if the host could not be asked). A missing, unknown or `other` license prints a warning and does not stop the mirror. Redistributing is your responsibility.
- A renamed or miscased Hugging Face repository is mirrored under the name Hugging Face answers with.
- Repositories with names that differ only in case or Unicode form are refused, since a filesystem that ignores case would merge them.
- Rate limits (429), server errors and dropped or stalled connections are retried, waiting as long as the host asks. An interrupted file resumes where it stopped when the host honours ranges.
- With `--dir`, files that already match are not downloaded again. The directory must hold nothing else, because everything in it goes into the torrent.
- Running it again for the same commit publishes another revision.
- If the host deletes the repository or limits traffic, only peers can serve it.

**`pull`** flags: `--tracker`, `--output` (default `publisher/repo`), `--user-id`, `--secret`. Without `@revision` it takes the head. Before downloading it checks that:

1. the revision names the requested repository (and revision);
2. its ID and signature verify against the publisher key;
3. that key equals the one pinned for this tracker and publisher;
4. the registry's torrent hashes to both signed info hashes.

When pulling the head, the revision must also be, or verifiably descend from, the head last pulled from this repository (kept in `<config>/seen/`). A taken-down revision in between breaks that proof, so the pull fails until you delete the file named in the error.

The key is pinned on first use, in `<config>/pins/`. A changed key is an error; delete the pin file named in the message only after confirming the change with the publisher. The download itself is `wl get`.

Limit: on a first pull, a registry can serve an older, validly signed head. Pin a `@revision` when the exact version matters.

---

## Torrent Format (Hybrid v1+v2)

The info dict includes both v1 and v2 fields:

```
info = {
    "file tree": { ... },        # v2: nested path → {length, pieces root}
    "length": N,                  # v1: total file size (single file)
    "meta version": 2,            # v2 marker
    "name": "...",                # shared
    "piece length": 262144,       # shared; follows the content size
    "pieces": <SHA-1 hashes>,     # v1: concatenated 20-byte SHA-1 per piece
    "source": "your-source-tag"     # branding
}
```

For multi-file torrents, `length` is replaced by `files` (v1 file list). The list follows the order of the v2 file tree, and with more than one file, each file that ends off a piece boundary (the last one included) is followed by a BEP 47 pad file (`attr: "p"`, path `.pad/<length>`). Pad bytes are zeros: they count in the v1 `pieces` but are not content, and a client must not write them to disk.

A torrent with no content bytes (an empty file, or a directory of only empty files) is written but libtorrent refuses to load it. Empty files next to non-empty ones are fine.

**Info hashes changed.** Torrents made before the BEP 52 padding and BEP 47 pad file fixes have different v1 and v2 info hashes from torrents made now for the same content. libtorrent 2.x rejects most of the old ones; recreate and re-register them.

The top-level metainfo also includes `piece layers` (v2 Merkle tree intermediate hashes) for files spanning multiple pieces.

