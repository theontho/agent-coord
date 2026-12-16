package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// "disk-pool setup" runs as root but works in directories its unprivileged
// owner may control (their home; a pool directory of theirs), where any name
// can be swapped for a symlink at any moment. So it writes there only through
// an open directory (os.Root, which no symlink leads out of), replaces files
// by rename instead of opening them, and changes owners on open descriptors.

// makeSlotDir creates a slot's directory in the pool, if it is absent.
func makeSlotDir(poolPath, name string) error {
	root, err := os.OpenRoot(poolPath)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// giveSlot makes a slot's directory its owner's, private to them. It must be
// a directory (not a link to one) that is root's or already the owner's.
func giveSlot(poolPath, name string, uid, gid int) error {
	root, err := os.OpenRoot(poolPath)
	if err != nil {
		return err
	}
	defer root.Close()
	seen, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !seen.IsDir() {
		return fmt.Errorf("%s is not a directory", filepath.Join(poolPath, name))
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(seen, info) {
		return fmt.Errorf("%s changed while it was being set up", filepath.Join(poolPath, name))
	}
	if have, ok := fileOwner(info); ok && have != uid && have != os.Geteuid() {
		return fmt.Errorf("%s belongs to user %d", filepath.Join(poolPath, name), have)
	}
	if err := diskPoolChown(f, uid, gid); err != nil {
		return err
	}
	return f.Chmod(0o700)
}

// replaceInRoot writes name in root through a new temporary file; own (if
// any) sets the open file's owner before it gets its name.
func replaceInRoot(root *os.Root, name string, data []byte, own func(*os.File) error) error {
	tmp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+"."+strconv.Itoa(os.Getpid())+".tmp")
	_ = root.Remove(tmp)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil && own != nil {
		err = own(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// writeOwned writes the owner's file at path, creating its directories as
// theirs. Inside their home nothing outside it can be reached; a path
// elsewhere (AGENT_COORD_STATE_DIR) is the caller's choice.
func writeOwned(home, path string, data []byte, uid, gid int) error {
	base := home
	rel, err := filepath.Rel(home, path)
	if err != nil || !filepath.IsLocal(rel) {
		base, rel = filepath.Dir(path), filepath.Base(path)
		if err := os.MkdirAll(base, 0o700); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	own := func(f *os.File) error { return diskPoolChown(f, uid, gid) }
	made := ""
	for _, part := range splitPath(filepath.Dir(rel)) {
		made = filepath.Join(made, part)
		switch err := root.Mkdir(made, 0o700); {
		case errors.Is(err, fs.ErrExist):
			continue
		case err != nil:
			return err
		}
		f, err := root.Open(made)
		if err != nil {
			return err
		}
		err = own(f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return replaceInRoot(root, rel, data, own)
}

// splitPath is the names of a relative path.
func splitPath(rel string) []string {
	if rel == "." || rel == "" {
		return nil
	}
	dir, name := filepath.Split(rel)
	return append(splitPath(filepath.Clean(dir)), name)
}
