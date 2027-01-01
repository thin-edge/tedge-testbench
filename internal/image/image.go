// Package image unpacks an SD card image and lists its chunks.
package image

import (
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ulikunitz/xz"

	"github.com/thin-edge/tedge-testbench/internal/cache"
	"github.com/thin-edge/tedge-testbench/internal/flash"
)

const chunkSize = 1 << 20

// Image is an unpacked image and its chunk list.
type Image struct {
	Raw    string
	Size   int64
	Chunks []string
}

// Job returns the flash job that puts the image on the disk.
func (i *Image) Job(disk string) flash.Job {
	return flash.Job{Disk: disk, Size: i.Size, ChunkSize: chunkSize, Chunks: i.Chunks}
}

// Prepare unpacks the image (.bz2, .gz, .xz or raw) into the cache directory. A second call for an
// unchanged image returns the cached result, because unpacking takes minutes. The cache makes room
// before, and may be nil.
func Prepare(path, cacheDir string, c *cache.Cache) (*Image, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", path, info.Size(), info.ModTime().UnixNano()))
	base := filepath.Join(cacheDir, hex.EncodeToString(key[:8]))
	rawPath, listPath := base+".img", base+".json"

	if err := c.UseImage(listPath); err != nil {
		return nil, err
	}
	if cached, err := load(rawPath, listPath); err == nil {
		return cached, nil
	}
	c.MakeRoom(unpackedSize(path, info.Size()))

	src, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	reader, err := unpacker(path, bufio.NewReaderSize(src, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	raw, err := os.Create(rawPath)
	if err != nil {
		return nil, err
	}
	defer raw.Close()
	img := &Image{Raw: rawPath}
	buf := make([]byte, chunkSize)
	for {
		n, err := readChunk(reader, buf)
		if n > 0 {
			if _, err := raw.Write(buf[:n]); err != nil {
				return nil, err
			}
			img.Size += int64(n)
			img.Chunks = append(img.Chunks, flash.Hash(buf[:n]))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("unpack %s: %w", path, err)
		}
	}
	if img.Size == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	if err := raw.Close(); err != nil {
		return nil, err
	}
	// The list is written last, so an interrupted run leaves no usable cache entry.
	list, err := json.Marshal(img)
	if err != nil {
		return nil, err
	}
	return img, os.WriteFile(listPath, list, 0o644)
}

// readChunk fills buf. Unlike io.ReadFull it returns io.EOF for a short last chunk, so that the
// io.ErrUnexpectedEOF of a truncated archive stays an error.
func readChunk(r io.Reader, buf []byte) (n int, err error) {
	for n < len(buf) && err == nil {
		var read int
		read, err = r.Read(buf[n:])
		n += read
	}
	return n, err
}

func load(rawPath, listPath string) (*Image, error) {
	list, err := os.ReadFile(listPath)
	if err != nil {
		return nil, err
	}
	var img Image
	if err := json.Unmarshal(list, &img); err != nil {
		return nil, err
	}
	info, err := os.Stat(rawPath)
	if err != nil {
		return nil, err
	}
	if info.Size() != img.Size {
		return nil, errors.New("cached image has the wrong size")
	}
	return &img, nil
}

// unpackedSize is a guess, because most formats only tell the size at their end. The images of
// tedge-rugix-image have about 4 times the size of their archive.
func unpackedSize(path string, size int64) int64 {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".bz2", ".gz", ".xz":
		return 5 * size
	}
	return size
}

func unpacker(path string, r io.Reader) (io.Reader, error) {
	switch ext := strings.ToLower(filepath.Ext(path)); ext {
	case ".bz2":
		return bzip2.NewReader(r), nil
	case ".gz":
		return gzip.NewReader(r)
	case ".xz":
		return xz.NewReader(r)
	case ".img", ".wic", ".sdimg", ".raw":
		return r, nil
	default:
		return nil, fmt.Errorf("unsupported image type %q, use .bz2, .gz, .xz, .img, .wic or .sdimg", ext)
	}
}
