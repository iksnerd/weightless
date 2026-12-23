package client

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// checkPaths rejects torrent-supplied names that could reach outside the data
// directory: empty components, "." and "..", components holding a path
// separator (either flavour) or NUL, and drive-relative names. It must pass
// before storage is opened, and checks the names the storage will really use:
// for a v2 torrent those come from the file tree, not the v1 file list.
func checkPaths(info *metainfo.Info) error {
	if !info.IsDir() {
		return checkComponents([]string{info.BestName()})
	}
	for _, file := range info.UpvertedFiles() {
		if err := checkComponents(file.BestPath()); err != nil {
			return err
		}
	}
	return nil
}

func checkComponents(components []string) error {
	if len(components) == 0 {
		return fmt.Errorf("empty file path")
	}
	for _, c := range components {
		switch {
		case c == "" || c == "." || c == "..":
			return fmt.Errorf("path component %q not allowed", c)
		case strings.ContainsAny(c, "/\\\x00"):
			return fmt.Errorf("path component %q contains separator or NUL", c)
		case filepath.IsAbs(c) || filepath.VolumeName(c) != "":
			return fmt.Errorf("absolute path component %q not allowed", c)
		}
	}
	return nil
}

// isPadFile reports whether a file is BEP 47 padding, which is never stored.
func isPadFile(file metainfo.FileInfo) bool {
	return strings.ContainsRune(file.Attr, 'p')
}

// filePath is where a file lives relative to the data directory. A multi-file
// torrent's files sit directly in it, without a directory named after the
// torrent; a single-file torrent's one file is called singleName, or the
// torrent's own name for it when that is empty.
func filePath(info *metainfo.Info, file metainfo.FileInfo, singleName string) string {
	if !info.IsDir() {
		if singleName == "" {
			return info.BestName()
		}
		return singleName
	}
	return filepath.Join(file.BestPath()...)
}

// newFileStorage stores a torrent's files under dir. Completion is kept only in
// memory: whatever is on disk gets hashed again on the next run, so there is no
// state file that could disagree with the data. With usePartFiles, a file keeps
// a ".part" suffix until all of it has been verified.
//
// The library refuses file paths that pass through a symlink leading outside
// dir, but only checks when the torrent is opened.
func newFileStorage(dir, singleName string, usePartFiles bool) storage.ClientImplCloser {
	return storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir,
		FilePathMaker: func(o storage.FilePathMakerOpts) string {
			return filePath(o.Info, *o.File, singleName)
		},
		PieceCompletion: storage.NewMapPieceCompletion(),
		UsePartFiles:    g.Some(usePartFiles),
		// A mapped file truncated by someone else kills the process.
		DisableMmap: true,
		// Don't make finished files read-only, or chmod the user's files.
		KeepFileModes: true,
	})
}

// checkDataFiles requires every file of the torrent to exist under dir with
// exactly its recorded size, so that seeding never has a reason to write.
func checkDataFiles(info *metainfo.Info, dir, singleName string) error {
	for _, file := range info.UpvertedFiles() {
		if isPadFile(file) {
			continue
		}
		path := filepath.Join(dir, filePath(info, file, singleName))
		stat, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("data file: %w", err)
		}
		if stat.Mode()&fs.ModeType != 0 || stat.Size() != file.Length {
			return fmt.Errorf("data file %s: want a regular file of %d bytes, got %s of %d", path, file.Length, stat.Mode(), stat.Size())
		}
	}
	return nil
}
