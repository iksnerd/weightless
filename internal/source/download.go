package source

import (
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
)

// Download puts exactly the snapshot's files into dir, each checked against its
// listed size and hash. Files already there with the right content are kept, so
// an interrupted download can be run again. starting is called before each
// fetch.
func (s Snapshot) Download(dir string, starting func(n int, f File)) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Root keeps every path, symlinks included, inside dir.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	// Everything in dir ends up in the torrent, so refuse anything else first.
	listed := make(map[string]bool, len(s.Files))
	for _, f := range s.Files {
		listed[f.Path] = true
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !listed[name] || !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a file of this repository; remove it from %s", name, dir)
		}
		return nil
	})
	if err != nil {
		return err
	}

	for i, f := range s.Files {
		if have, err := root.Open(f.Path); err == nil {
			err = verify(have, io.Discard, f)
			have.Close()
			if err == nil {
				continue
			}
		}
		starting(i+1, f)
		if err := s.fetch(root, f); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	return nil
}

func (s Snapshot) fetch(root *os.Root, f File) error {
	resp, err := get(s.WebSeed() + s.Commit + "/" + escapePath(f.Path))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := root.MkdirAll(path.Dir(f.Path), 0o755); err != nil {
		return err
	}
	out, err := root.Create(f.Path)
	if err != nil {
		return err
	}
	return errors.Join(verify(resp.Body, out, f), out.Close())
}

// verify copies r to w and fails unless it has the listed size and hash.
func verify(r io.Reader, w io.Writer, f File) error {
	var h hash.Hash
	want := f.SHA256
	if want != "" {
		h = sha256.New()
	} else {
		h, want = sha1.New(), f.GitSHA1
		fmt.Fprintf(h, "blob %d\x00", f.Size)
	}
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, f.Size+1))
	if err != nil {
		return err
	}
	if n != f.Size || fmt.Sprintf("%x", h.Sum(nil)) != want {
		return errors.New("content does not match the size and hash the provider lists")
	}
	return nil
}
