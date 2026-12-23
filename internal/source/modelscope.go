package source

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
)

// modelScope adapts modelscope.cn. A private repository cannot be listed or
// downloaded without a token, so no separate check is needed: a mirror of one
// fails.
type modelScope struct{}

const (
	modelScopeCap         = 3000 // entries a model listing stops at
	modelScopeMaxRequests = 2000 // for one model listing
	modelScopePage        = 500  // entries of a dataset listing
	modelScopeMaxPages    = 200
)

func (modelScope) defaultRevision() string { return "master" }

func modelScopeKind(repo Repo) string {
	if repo.Dataset {
		return "datasets"
	}
	return "models"
}

func (modelScope) page(endpoint string, repo Repo) string {
	return endpoint + "/" + modelScopeKind(repo) + "/" + repo.ID
}

// call unwraps the envelope every ModelScope reply comes in.
func (modelScope) call(target string, data any) error {
	// Code is the one status field every reply has; errors carry their own.
	reply := struct {
		Code    int64
		Message string
		Data    any
	}{Data: data}
	if err := getJSON(target, &reply); err != nil {
		return err
	}
	if reply.Code != 200 {
		return fmt.Errorf("ModelScope: %q (%s)", reply.Message, target)
	}
	return nil
}

func (m modelScope) list(endpoint string, repo Repo, revision string) (listing, error) {
	api := endpoint + "/api/v1/" + modelScopeKind(repo) + "/" + repo.ID

	license, err := m.details(endpoint, repo)
	if err != nil {
		return listing{}, err
	}
	var history struct{ Commit []struct{ Id string } }
	if err := m.call(api+"/commits?PageSize=1&PageNumber=1&Ref="+url.QueryEscape(revision), &history); err != nil {
		return listing{}, err
	}
	if len(history.Commit) == 0 {
		return listing{}, fmt.Errorf("%s has no revision %q", repo.ID, revision)
	}
	commit := history.Commit[0].Id

	var files []File
	if repo.Dataset {
		files, err = m.pages(api, commit)
	} else {
		requests := 0
		files, err = m.walk(api, commit, "", &requests)
	}
	if err != nil {
		return listing{}, err
	}
	return listing{commit: commit, license: license, files: files}, nil
}

// details reads what the documented API says about a repository: its licence,
// and whether others can download it at all. Only the second can fail a mirror.
func (modelScope) details(endpoint string, repo Repo) (license string, err error) {
	var reply struct {
		Success bool
		Data    struct {
			License        any
			Gated, Private bool
		}
	}
	if err := getJSON(endpoint+"/openapi/v1/"+modelScopeKind(repo)+"/"+repo.ID, &reply); err != nil || !reply.Success {
		return "unknown", nil
	}
	if reply.Data.Gated || reply.Data.Private {
		return "", fmt.Errorf("%s is private or gated, so others could not fetch it from ModelScope", repo.ID)
	}
	return licenseText(reply.Data.License), nil
}

type modelScopeEntry struct {
	Path, Type, Sha256 string
	Size               int64
}

func (e modelScopeEntry) isDir() bool { return e.Type == "tree" }

func (e modelScopeEntry) file() File { return File{Path: e.Path, Size: e.Size, SHA256: e.Sha256} }

// walk lists a model's directory. ModelScope stops a list at 3000 entries
// without saying so, so a list that long is read again a level at a time.
func (m modelScope) walk(api, commit, root string, requests *int) ([]File, error) {
	entries, err := m.entries(api, commit, root, true, requests)
	if err != nil {
		return nil, err
	}
	whole := len(entries) < modelScopeCap
	if !whole {
		if entries, err = m.entries(api, commit, root, false, requests); err != nil {
			return nil, err
		}
		if len(entries) >= modelScopeCap {
			return nil, fmt.Errorf("directory %q has too many entries for ModelScope to list", root)
		}
	}
	var files []File
	for _, e := range entries {
		switch {
		case !e.isDir():
			files = append(files, e.file())
		case !whole:
			under, err := m.walk(api, commit, e.Path, requests)
			if err != nil {
				return nil, err
			}
			files = append(files, under...)
		}
	}
	return files, nil
}

func (m modelScope) entries(api, commit, root string, recursive bool, requests *int) ([]modelScopeEntry, error) {
	if *requests++; *requests > modelScopeMaxRequests {
		return nil, fmt.Errorf("listing needs more than %d requests", modelScopeMaxRequests)
	}
	query := url.Values{"Revision": {commit}, "Recursive": {"False"}}
	if recursive {
		query.Set("Recursive", "True")
	}
	if root != "" {
		query.Set("Root", root)
	}
	var tree struct{ Files []modelScopeEntry }
	err := m.call(api+"/repo/files?"+query.Encode(), &tree)
	return tree.Files, err
}

// pages lists a dataset, which comes a page at a time with a total.
func (m modelScope) pages(api, commit string) ([]File, error) {
	listing := api + "/repo/tree?Recursive=True&Revision=" + url.QueryEscape(commit) +
		"&PageSize=" + strconv.Itoa(modelScopePage) + "&PageNumber="
	var files []File
	seen := 0
	for page := 1; page <= modelScopeMaxPages; page++ {
		var tree struct {
			TotalCount int
			Files      []modelScopeEntry
		}
		if err := m.call(listing+strconv.Itoa(page), &tree); err != nil {
			return nil, err
		}
		for _, e := range tree.Files {
			if !e.isDir() {
				files = append(files, e.file())
			}
		}
		seen += len(tree.Files)
		if seen >= tree.TotalCount {
			return files, nil
		}
		if len(tree.Files) == 0 {
			break
		}
	}
	// A partial list would publish a partial repository.
	return nil, errors.New("could not list all files of the dataset")
}
