package image

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/thin-edge/tedge-testbench/internal/flash"
)

func gz(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUnpacksAndCaches(t *testing.T) {
	dir := t.TempDir()
	path, cache := filepath.Join(dir, "a.wic.gz"), filepath.Join(dir, "cache")
	content := bytes.Repeat([]byte("0123456789"), chunkSize/8)
	write(t, path, gz(t, content))

	img, err := Prepare(path, cache, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := img.Job("/dev/x").Validate(); err != nil {
		t.Error(err)
	}
	if len(img.Chunks) != 2 || img.Chunks[1] != flash.Hash(content[chunkSize:]) {
		t.Errorf("wrong chunks: %v", img.Chunks)
	}
	raw, _ := os.ReadFile(img.Raw)
	if !bytes.Equal(raw, content) {
		t.Error("unpacked image differs")
	}

	before, _ := os.Stat(img.Raw)
	again, err := Prepare(path, cache, nil)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(again.Raw)
	if again.Raw != img.Raw || !before.ModTime().Equal(after.ModTime()) {
		t.Error("an unchanged image was unpacked again")
	}
}

func TestRefusesTruncatedArchive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.wic.gz")
	packed := gz(t, bytes.Repeat([]byte("0123456789"), chunkSize/8))
	write(t, path, packed[:len(packed)-20])
	for range 2 {
		if _, err := Prepare(path, filepath.Join(dir, "cache"), nil); err == nil {
			t.Fatal("a truncated image was accepted")
		}
	}
}
