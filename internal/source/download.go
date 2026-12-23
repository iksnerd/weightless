package source

import (
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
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
			err = verify(have, f)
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

// fetch downloads one file, going on where a dropped connection left off.
func (s Snapshot) fetch(root *os.Root, f File) error {
	if err := root.MkdirAll(path.Dir(f.Path), 0o755); err != nil {
		return err
	}
	for failures := 0; ; {
		received, again, err := s.attempt(root, f)
		if err == nil || !again {
			return err
		}
		// A connection that keeps delivering is not given up on.
		if failures++; received > 0 {
			failures = 1
		}
		if failures == attempts {
			return err
		}
		pause(failures, 0, err)
	}
}

// attempt adds to whatever of the file is there. again reports that another
// attempt may succeed.
func (s Snapshot) attempt(root *os.Root, f File) (received int64, again bool, err error) {
	out, err := root.OpenFile(f.Path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return 0, false, err
	}
	defer func() { err = errors.Join(err, out.Close()) }()

	h, want := f.hasher()
	have, err := io.Copy(h, out)
	if err != nil {
		return 0, false, err
	}
	if have >= f.Size {
		have = 0
	}
	target := s.WebSeed() + s.Commit + "/" + escapePath(f.Path)
	resp, err := get(target, have)
	if err != nil {
		return 0, false, err
	}
	// Not every host honours a range; some send only the range as a 200.
	if have > 0 && !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", have)) ||
		have > 0 && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		have = 0
		if resp, err = get(target, 0); err != nil {
			return 0, false, err
		}
	}
	defer resp.Body.Close()
	if have == 0 {
		h, want = f.hasher()
		if err := out.Truncate(0); err != nil {
			return 0, false, err
		}
		if _, err := out.Seek(0, io.SeekStart); err != nil {
			return 0, false, err
		}
	}

	received, err = io.Copy(io.MultiWriter(out, h), io.LimitReader(resp.Body, f.Size-have+1))
	switch {
	case err != nil:
		return received, true, err
	case have+received < f.Size:
		return received, true, io.ErrUnexpectedEOF
	case have+received != f.Size || fmt.Sprintf("%x", h.Sum(nil)) != want:
		// What was there before may be the wrong part, so start over once.
		return 0, have > 0, errors.Join(errMismatch, out.Truncate(0))
	}
	return received, false, nil
}

var errMismatch = errors.New("content does not match the size and hash the provider lists")

// hasher returns the hash the file is listed with, and its expected sum.
func (f File) hasher() (hash.Hash, string) {
	if f.SHA256 != "" {
		return sha256.New(), f.SHA256
	}
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", f.Size)
	return h, f.GitSHA1
}

// verify fails unless r has the listed size and hash.
func verify(r io.Reader, f File) error {
	h, want := f.hasher()
	n, err := io.Copy(h, io.LimitReader(r, f.Size+1))
	if err != nil {
		return err
	}
	if n != f.Size || fmt.Sprintf("%x", h.Sum(nil)) != want {
		return errMismatch
	}
	return nil
}
