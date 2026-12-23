// Package source reads public repositories from model hosts.
//
// A provider only says what is in one commit of a repository. Checking names,
// downloading and verifying are done here, once, so no provider can skip them.
package source

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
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
	// License is what the repository states: empty if nothing, "unknown" if
	// the host could not be asked.
	License string
	Files   []File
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
	// list pins revision to a commit and lists all its files.
	list(endpoint string, repo Repo, revision string) (listing, error)
}

// listing is what a host says about one commit.
type listing struct {
	commit  string
	id      string // the repository's name on the host, if it said
	license string
	files   []File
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
	l, err := s.provider.list(s.endpoint, repo, revision)
	if err != nil {
		return Snapshot{}, err
	}
	if !commitID.MatchString(l.commit) {
		return Snapshot{}, fmt.Errorf("unexpected commit ID %q", l.commit)
	}
	if len(l.files) == 0 {
		return Snapshot{}, fmt.Errorf("%s has no files", repo.ID)
	}
	if err := checkNames(l.files); err != nil {
		return Snapshot{}, err
	}
	// A renamed or miscased repository answers under its real name, which is
	// the one that will go on working.
	if l.id != "" {
		if !repoID.MatchString(l.id) {
			return Snapshot{}, fmt.Errorf("the host answered with an unexpected name %q", l.id)
		}
		repo.ID = l.id
	}
	return Snapshot{Commit: l.commit, Page: s.provider.page(s.endpoint, repo),
		License: printable(l.license, maxLicense), Files: l.files}, nil
}

// checkNames refuses names that are unsafe, or that a filesystem which ignores
// case or Unicode form would merge, silently putting one file's bytes under
// another's name.
func checkNames(files []File) error {
	fold := cases.Fold()
	seen := make(map[string]string)
	for _, f := range files {
		if !safePath(f.Path) {
			return fmt.Errorf("unsafe file name %q", f.Path)
		}
		parts := strings.Split(f.Path, "/")
		for i := range parts {
			prefix := strings.Join(parts[:i+1], "/")
			key := fold.String(norm.NFC.String(prefix))
			if other, ok := seen[key]; ok && other != prefix {
				return fmt.Errorf("%q and %q clash on a filesystem that ignores case", other, prefix)
			}
			seen[key] = prefix
		}
	}
	return nil
}

// maxLicense bounds a licence, which goes into the revision message.
const maxLicense = 100

// printable drops control characters, as the text comes from the host.
func printable(s string, limit int) string {
	var out []rune
	for _, r := range s {
		if len(out) < limit && !unicode.IsControl(r) {
			out = append(out, r)
		}
	}
	return string(out)
}

// licenseText reads a licence given as a name or a list of names.
func licenseText(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case []any:
		names := make([]string, 0, len(v))
		for _, n := range v {
			if s, ok := n.(string); ok {
				names = append(names, s)
			}
		}
		return strings.Join(names, ", ")
	}
	return ""
}

// safePath reports whether name stays inside the directory it is written to
// and out of the place a torrent keeps its padding.
func safePath(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return filepath.IsLocal(name) && path.Clean(name) == name && name != "." &&
		!strings.ContainsAny(name, "\\\x00") && first != ".pad"
}

// escapePath escapes each segment of a slash-separated path for a URL.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}
