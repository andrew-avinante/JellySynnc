package strm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/andrew-avinante/JellySynnc/internal/config"
	"github.com/andrew-avinante/JellySynnc/internal/jellyfin"
)

func relativePath(file string, remote config.RemoteConfig) (string, error) {
	root := strings.TrimRight(remote.GetRootStart(), "/") + "/"
	rel, ok := strings.CutPrefix(file, root)
	if !ok || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || strings.ContainsAny(rel, "\\\r\n") {
		return "", fmt.Errorf("invalid media path under root_start %q", root)
	}
	return rel, nil
}

func BuildURL(filePath string, remote config.RemoteConfig) (string, error) {
	rel, err := relativePath(filePath, remote)
	if err != nil {
		return "", err
	}
	base := strings.TrimRight(remote.GetStrmURL(), "/")
	if base == "" {
		return "", fmt.Errorf("empty strm_url")
	}
	return base + "/" + rel, nil
}

func BuildPath(item jellyfin.MediaItem, localPath string, remote config.RemoteConfig, resolutionSuffix string) (string, error) {
	relative, err := relativePath(item.FilePath, remote)
	if err != nil {
		return "", err
	}
	parts := strings.Split(relative, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("unexpected path structure: %q", relative)
	}

	// Strip the remote library name (first component)
	mediaParts := parts[1:]

	filename := mediaParts[len(mediaParts)-1]
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))

	var dir string
	if len(mediaParts) > 1 {
		dir = filepath.Join(append([]string{localPath}, mediaParts[:len(mediaParts)-1]...)...)
	} else {
		dir = localPath
	}

	if resolutionSuffix != "" {
		stem = stem + " - " + resolutionSuffix
	}

	return filepath.Join(dir, stem+".strm"), nil
}

func Write(path string, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("creating directories for %q: %w", path, err)
	}
	return os.WriteFile(path, []byte(content), 0644)
}

func Delete(path string) error {
	if filepath.Ext(path) != ".strm" {
		return fmt.Errorf("refusing to delete non-.strm file: %s", path)
	}
	return os.Remove(path)
}
