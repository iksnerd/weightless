package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/anacrolix/torrent/metainfo"
)

// claimFile records, per owner, the files its downloads into a folder wrote.
// Only those may be replaced by a later download of the same owner.
const claimFile = ".wl-download"

// checkReserved rejects names a publisher must not choose: a git directory can
// run code, and claimFile decides what may be overwritten.
func checkReserved(info *metainfo.Info) error {
	for _, file := range info.UpvertedFiles() {
		path := filePath(info, file, "")
		for _, c := range strings.Split(filepath.ToSlash(path), "/") {
			if strings.EqualFold(c, ".git") || strings.EqualFold(c, claimFile) {
				return fmt.Errorf("file name %q not allowed", path)
			}
		}
	}
	return nil
}

// claim fails if the download would replace a file that is not owner's,
// otherwise records the files as owner's.
func claim(info *metainfo.Info, dir, owner string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	claims := map[string][]string{}
	recorded, err := root.ReadFile(claimFile)
	switch {
	case err == nil:
		if err := json.Unmarshal(recorded, &claims); err != nil {
			return fmt.Errorf("read %s: %w", filepath.Join(dir, claimFile), err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}

	mine := make(map[string]bool)
	for _, path := range claims[owner] {
		mine[path] = true
	}
	for _, file := range info.UpvertedFiles() {
		if isPadFile(file) {
			continue
		}
		path := filePath(info, file, "")
		if mine[path] {
			continue
		}
		// The second name is the one used until a file is complete.
		for _, name := range []string{path, path + ".part"} {
			if stat, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
				if err != nil {
					return err
				}
				if stat.Mode()&fs.ModeSymlink != 0 {
					return fmt.Errorf("%s is a symlink, not writing through it", filepath.Join(dir, name))
				}
				return fmt.Errorf("%s already exists and was not downloaded from %s: move it, or choose another --output",
					filepath.Join(dir, name), owner)
			}
		}
		claims[owner] = append(claims[owner], path)
	}
	slices.Sort(claims[owner])

	recorded, err = json.Marshal(claims)
	if err != nil {
		return err
	}
	return root.WriteFile(claimFile, recorded, 0o644)
}
