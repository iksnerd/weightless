// Package source reads public repositories from model hosts.
//
// A provider only says what is in one commit of a repository. Checking names,
// downloading and verifying are done here, once, so no provider can skip them.
package source

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Repo names a repository on a provider.
type Repo struct {
	ID      string // NAME or ORG/NAME
	Dataset bool
}

// File is a file of a commit and the hash its host lists for it. One of the
// hashes is set.
type File struct {
	Path    string
	Size    int64
	SHA256  string
	GitSHA1 string // git blob ID
}

// Snapshot is one commit of a repository.
type Snapshot struct {
	Commit string
	Page   string // the repository's address on the host
	Files  []File
}

// WebSeed is the BEP 19 URL of a torrent named after the commit: a client asks
// for this, then the torrent name, then the file path.
func (s Snapshot) WebSeed() string { return s.Page + "/resolve/" }

// provider adapts one host. Its files must be served at
// page(repo)/resolve/<commit>/<path> without a token.
type provider interface {
	defaultRevision() string
	// page is the repository's address under endpoint.
	page(endpoint string, repo Repo) string
	// list pins revision to a commit and lists its files.
	list(endpoint string, repo Repo, revision string) (commit string, files []File, err error)
}

type host struct {
	provider    provider
	endpoint    string
	endpointEnv string // overrides endpoint
}

var hosts = map[string]host{
	"huggingface": {huggingFace{}, "https://huggingface.co", "HF_ENDPOINT"},
	"modelscope":  {modelScope{}, "https://modelscope.cn", "MODELSCOPE_ENDPOINT"},
}

// Names lists the providers.
func Names() []string { return slices.Sorted(maps.Keys(hosts)) }

// Source is a provider at an address.
type Source struct {
	provider provider
	endpoint string
}

// Open returns the named provider. An empty endpoint means its environment
// variable, or else its public address.
func Open(name, endpoint string) (*Source, error) {
	h, ok := hosts[name]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q: use one of %s", name, strings.Join(Names(), ", "))
	}
	if endpoint == "" {
		endpoint = os.Getenv(h.endpointEnv)
	}
	if endpoint == "" {
		endpoint = h.endpoint
	}
	return &Source{h.provider, strings.TrimRight(endpoint, "/")}, nil
}

// repoID allows no segment to start with a dot, so none can climb out of the
// URL path it is put in.
var repoID = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)?$`)

var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Resolve pins a revision, or the provider's default branch when it is empty,
// and lists its files.
func (s *Source) Resolve(repo Repo, revision string) (Snapshot, error) {
	if !repoID.MatchString(repo.ID) {
		return Snapshot{}, fmt.Errorf("source must be a repository such as org/name, got %q", repo.ID)
	}
	if revision == "" {
		revision = s.provider.defaultRevision()
	}
	commit, files, err := s.provider.list(s.endpoint, repo, revision)
	if err != nil {
		return Snapshot{}, err
	}
	if !commitID.MatchString(commit) {
		return Snapshot{}, fmt.Errorf("unexpected commit ID %q", commit)
	}
	if len(files) == 0 {
		return Snapshot{}, fmt.Errorf("%s has no files", repo.ID)
	}
	for _, f := range files {
		if !safePath(f.Path) {
			return Snapshot{}, fmt.Errorf("unsafe file name %q", f.Path)
		}
	}
	return Snapshot{Commit: commit, Page: s.provider.page(s.endpoint, repo), Files: files}, nil
}

// safePath reports whether name stays inside the directory it is written to
// and out of the place a torrent keeps its padding.
func safePath(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return filepath.IsLocal(name) && path.Clean(name) == name && name != "." &&
		!strings.ContainsAny(name, "\\\x00") && first != ".pad"
}

// client has no overall timeout: model files take as long as they take.
var client = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = time.Minute
	return t
}()}

func get(target string) (*http.Response, error) {
	resp, err := client.Get(target)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		hint := ""
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			hint = " (a missing, private or gated repository, or an unknown revision)"
		}
		return nil, fmt.Errorf("%s returned %d%s", target, resp.StatusCode, hint)
	}
	return resp, nil
}

// maxListing bounds one page of a file list.
const maxListing = 32 << 20

func getJSON(target string, out any) error {
	resp, err := get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListing)).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}
	return nil
}

// escapePath escapes each segment of a slash-separated path for a URL.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}
