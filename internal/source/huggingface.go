package source

import (
	"fmt"
	"net/url"
)

type huggingFace struct{}

func (huggingFace) defaultRevision() string { return "main" }

func (huggingFace) page(endpoint string, repo Repo) string {
	if repo.Dataset {
		return endpoint + "/datasets/" + repo.ID
	}
	return endpoint + "/" + repo.ID
}

func (huggingFace) list(endpoint string, repo Repo, revision string) (listing, error) {
	kind := "models"
	if repo.Dataset {
		kind = "datasets"
	}
	var info struct {
		ID   string `json:"id"`
		SHA  string `json:"sha"`
		Card struct {
			License     any    `json:"license"`
			LicenseName string `json:"license_name"` // what "other" stands for
		} `json:"cardData"`
		Private bool `json:"private"`
		Gated   any  `json:"gated"` // false, "auto" or "manual"
		Files   []struct {
			Name   string `json:"rfilename"`
			Size   int64  `json:"size"`
			BlobID string `json:"blobId"`
			LFS    *struct {
				SHA256 string `json:"sha256"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := getJSON(endpoint+"/api/"+kind+"/"+repo.ID+"/revision/"+url.PathEscape(revision)+"?blobs=true", &info); err != nil {
		return listing{}, err
	}
	// The web seed is fetched without a token.
	if info.Private || (info.Gated != nil && info.Gated != false) {
		return listing{}, fmt.Errorf("%s is private or gated, so others could not fetch it from Hugging Face", repo.ID)
	}
	files := make([]File, len(info.Files))
	for i, f := range info.Files {
		files[i] = File{Path: f.Name, Size: f.Size}
		if f.LFS != nil {
			files[i].SHA256 = f.LFS.SHA256
		} else {
			files[i].GitSHA1 = f.BlobID
		}
	}
	license := licenseText(info.Card.License)
	if info.Card.LicenseName != "" {
		license += " (" + info.Card.LicenseName + ")"
	}
	return listing{commit: info.SHA, id: info.ID, license: license, files: files}, nil
}
