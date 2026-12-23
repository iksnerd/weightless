package source

import (
	"fmt"
	"net/url"
	"strconv"
)

// modelScope adapts modelscope.cn. A private repository cannot be listed or
// downloaded without a token, so no separate check is needed: a mirror of one
// fails.
type modelScope struct{}

// The pages of a dataset's listing, and how many are followed.
const (
	modelScopePage     = 500
	modelScopeMaxPages = 200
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

func (m modelScope) list(endpoint string, repo Repo, revision string) (string, []File, error) {
	api := endpoint + "/api/v1/" + modelScopeKind(repo) + "/" + repo.ID

	var history struct{ Commit []struct{ Id string } }
	if err := m.call(api+"/commits?PageSize=1&PageNumber=1&Ref="+url.QueryEscape(revision), &history); err != nil {
		return "", nil, err
	}
	if len(history.Commit) == 0 {
		return "", nil, fmt.Errorf("%s has no revision %q", repo.ID, revision)
	}
	commit := history.Commit[0].Id

	// Models are listed whole, datasets a page at a time.
	listing := api + "/repo/files?Recursive=True&Revision=" + url.QueryEscape(commit)
	if repo.Dataset {
		listing = api + "/repo/tree?Recursive=True&Revision=" + url.QueryEscape(commit) +
			"&PageSize=" + strconv.Itoa(modelScopePage)
	}

	var files []File
	seen := 0
	for page := 1; page <= modelScopeMaxPages; page++ {
		target := listing
		if repo.Dataset {
			target += "&PageNumber=" + strconv.Itoa(page)
		}
		var tree struct {
			TotalCount int
			Files      []struct {
				Path, Type, Sha256 string
				Size               int64
			}
		}
		if err := m.call(target, &tree); err != nil {
			return "", nil, err
		}
		for _, f := range tree.Files {
			if f.Type != "tree" {
				files = append(files, File{Path: f.Path, Size: f.Size, SHA256: f.Sha256})
			}
		}
		seen += len(tree.Files)
		if !repo.Dataset || seen >= tree.TotalCount {
			return commit, files, nil
		}
		if len(tree.Files) == 0 {
			break
		}
	}
	// A partial list would publish a partial repository.
	return "", nil, fmt.Errorf("could not list all files of %s", repo.ID)
}
