package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// Resolve only paths below the configured mapping. Never follow a link
// encountered in the generated directory tree.
func openStream(root, path string, create bool) (*os.Root, string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || filepath.Ext(rel) != ".strm" {
		return nil, "", fmt.Errorf("unsafe stream path %s", path)
	}
	if create {
		if err := os.MkdirAll(root, 0755); err != nil {
			return nil, "", err
		}
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("invalid output root %s", root)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, "", err
	}
	dir := "."
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		info, err := r.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			r.Close()
			return nil, "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || (dir == rel && !info.Mode().IsRegular()) {
			r.Close()
			return nil, "", fmt.Errorf("unsafe file %s", path)
		}
	}
	return r, rel, nil
}

func installStream(root, path, content string, exists bool, hash string) (bool, error) {
	r, rel, err := openStream(root, path, true)
	if err != nil {
		return false, err
	}
	defer r.Close()
	_, err = r.Lstat(rel)
	missing := errors.Is(err, os.ErrNotExist)
	if !missing {
		if err != nil {
			return false, err
		}
		if !exists {
			return false, fmt.Errorf("destination already in use")
		}
		data, err := r.ReadFile(rel)
		if err != nil {
			return false, err
		}
		current := strings.TrimSpace(string(data))
		if current == content {
			return false, nil
		}
		if hash == "" || hash != digest(current) {
			return false, fmt.Errorf("refusing to overwrite unverified file")
		}
	}
	if err := r.MkdirAll(filepath.Dir(rel), 0755); err != nil {
		return false, err
	}
	// Network shares often lack hard-link support. Create new files
	// exclusively and use a same-directory rename for replacements.
	dest := rel
	if !missing {
		dest = filepath.Join(filepath.Dir(rel), uuid.NewString()+".tmp")
	}
	f, err := r.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return false, err
	}
	_, writeErr := f.WriteString(content)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		r.Remove(dest)
		return false, err
	}
	if !missing {
		defer r.Remove(dest)
		err = r.Rename(dest, rel)
	}
	return err == nil, err
}

func removeStream(root, path, hash string) error {
	r, rel, err := openStream(root, path, false)
	if err != nil {
		return err
	}
	defer r.Close()
	data, err := r.ReadFile(rel)
	if err != nil {
		return err
	}
	if digest(strings.TrimSpace(string(data))) != hash {
		return fmt.Errorf("refusing to delete modified stream %s", path)
	}
	return r.Remove(rel)
}
