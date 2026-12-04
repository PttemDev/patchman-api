package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MaxLocalFileBytes caps a file a form field reads from disk.
const MaxLocalFileBytes = 25 << 20

// LocalFilesEnabled turns on reading form-field file paths. Only the desktop
// app's embedded backend sets it (main.go): on a hosted server a path would
// read the server's own disk, so there a send with a path fails.
var LocalFilesEnabled bool

// ErrLocalFilesDisabled is returned for a file path on a backend that is not
// the desktop app's.
var ErrLocalFilesDisabled = errors.New("file paths only work in the PatchMan desktop app; attach the file instead")

// readLocalFile reads a form field's file path with the guards a path an AI
// agent may have written needs: an absolute path to a regular file, at most
// MaxLocalFileBytes, never inside a hidden folder (~/.ssh, ~/.aws, .git …)
// and never a key, certificate or .env file.
func readLocalFile(path string) ([]byte, error) {
	if !LocalFilesEnabled {
		return nil, ErrLocalFilesDisabled
	}
	if err := checkLocalFilePath(path); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("file not found: %s", path)
	}
	// A link must not lead into a place the path itself couldn't name.
	if err := checkLocalFilePath(resolved); err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("file not found: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	if info.Size() > MaxLocalFileBytes {
		return nil, fmt.Errorf("file is larger than %d MB: %s", MaxLocalFileBytes>>20, path)
	}
	return os.ReadFile(resolved)
}

var blockedFileSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".ppk"}

func checkLocalFilePath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("file path must be absolute: %s", path)
	}
	clean := filepath.Clean(path)
	for _, seg := range strings.Split(filepath.ToSlash(clean), "/") {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			return fmt.Errorf("files in hidden folders or hidden files can't be sent: %s", path)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		// App data: keychains, browser cookie and login stores, PatchMan's own DB.
		for _, dir := range []string{"Library", "AppData"} {
			p := filepath.Join(home, dir)
			if clean == p || strings.HasPrefix(clean, p+string(filepath.Separator)) {
				return fmt.Errorf("files in %s can't be sent: %s", p, path)
			}
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	if strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") || strings.HasPrefix(base, "id_ecdsa") || strings.HasPrefix(base, "id_dsa") {
		return fmt.Errorf("key files can't be sent: %s", path)
	}
	for _, suf := range blockedFileSuffixes {
		if strings.HasSuffix(base, suf) {
			return fmt.Errorf("key and certificate files can't be sent: %s", path)
		}
	}
	return nil
}
