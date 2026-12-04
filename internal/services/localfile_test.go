package services

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadLocalFileGuards(t *testing.T) {
	dir := t.TempDir()
	okFile := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(okFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	LocalFilesEnabled = false
	if _, err := readLocalFile(okFile); !errors.Is(err, ErrLocalFilesDisabled) {
		t.Fatalf("disabled: %v", err)
	}
	LocalFilesEnabled = true
	t.Cleanup(func() { LocalFilesEnabled = false })

	if b, err := readLocalFile(okFile); err != nil || string(b) != "hello" {
		t.Fatalf("ok file: %q %v", b, err)
	}

	hidden := filepath.Join(dir, ".ssh")
	_ = os.Mkdir(hidden, 0o700)
	keyFile := filepath.Join(hidden, "config")
	_ = os.WriteFile(keyFile, []byte("x"), 0o600)
	big := filepath.Join(dir, "big.bin")
	f, _ := os.Create(big)
	_ = f.Truncate(MaxLocalFileBytes + 1)
	f.Close()
	link := filepath.Join(dir, "innocent.txt")
	_ = os.Symlink(keyFile, link)

	if home, err := os.UserHomeDir(); err == nil {
		if _, err := readLocalFile(filepath.Join(home, "Library", "Cookies", "Cookies.binarycookies")); err == nil || !strings.Contains(err.Error(), "Library") {
			t.Errorf("~/Library: %v", err)
		}
	}
	for path, want := range map[string]string{
		"relative/report.txt":             "absolute",
		keyFile:                           "hidden",
		filepath.Join(dir, ".env"):        "hidden",
		filepath.Join(dir, "id_rsa"):      "key files",
		filepath.Join(dir, "server.pem"):  "certificate",
		filepath.Join(dir, "missing.txt"): "not found",
		dir:                               "regular file",
		big:                               "larger than",
		link:                              "hidden",
	} {
		if _, err := readLocalFile(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err=%v, want %q", path, err, want)
		}
	}
}

func TestMultipartFilePath(t *testing.T) {
	LocalFilesEnabled = true
	t.Cleanup(func() { LocalFilesEnabled = false })
	p := filepath.Join(t.TempDir(), "data.csv")
	_ = os.WriteFile(p, []byte("a,b"), 0o600)
	buf, ct, err := buildMultipartForm([]FormField{{Key: "file", Type: "file", Enabled: true, FilePath: p}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `filename="data.csv"`) || !strings.Contains(buf.String(), "a,b") || !strings.HasPrefix(ct, "multipart/form-data") {
		t.Errorf("multipart: %s", buf.String())
	}
	LocalFilesEnabled = false
	if _, _, err := buildMultipartForm([]FormField{{Key: "file", Type: "file", Enabled: true, FilePath: p}}); err == nil {
		t.Error("a file path must fail when local files are off")
	}
}
