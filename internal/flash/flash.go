// Package flash brings a disk to the exact content of an image, chunk by chunk.
// The host and the rescue system share the types in this package.
package flash

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// Job tells the rescue system what to put on which disk.
type Job struct {
	Disk      string `json:"disk"`
	Size      int64  `json:"size"`
	ChunkSize int64  `json:"chunkSize"`
	// Chunks holds the sha256 of each chunk. The last chunk may be shorter than ChunkSize.
	Chunks []string `json:"chunks"`
}

// Result is what the rescue system reports to the host.
type Result struct {
	Serial  string `json:"serial"`
	Error   string `json:"error,omitempty"`
	Written int64  `json:"written"`
}

// Validate refuses a job whose fields contradict each other.
func (j Job) Validate() error {
	if j.Disk == "" || j.Size <= 0 || j.ChunkSize <= 0 {
		return errors.New("job has no disk, size or chunk size")
	}
	if want := (j.Size + j.ChunkSize - 1) / j.ChunkSize; int64(len(j.Chunks)) != want {
		return fmt.Errorf("job has %d chunks, but the size needs %d", len(j.Chunks), want)
	}
	return nil
}

func (j Job) chunkRange(i int) (offset, length int64) {
	offset = int64(i) * j.ChunkSize
	return offset, min(j.ChunkSize, j.Size-offset)
}

// Disk is the part of a block device that Write needs.
type Disk interface {
	io.ReaderAt
	io.WriterAt
	// Flush writes everything to the medium and drops cached content, so that later reads come
	// from the medium.
	Flush() error
}

// Fetch returns a range of the image.
type Fetch func(offset, length int64) ([]byte, error)

// Write makes the start of the disk identical to the image and returns the bytes written.
// Chunks that are already right are left alone, which saves time and wear on SD cards. Written
// chunks are read back from the medium. progress is called after every chunk that was handled.
func Write(disk Disk, job Job, fetch Fetch, progress func(step string, done, total int)) (int64, error) {
	if err := job.Validate(); err != nil {
		return 0, err
	}
	var written int64
	var changed []int
	zeros := make([]byte, job.ChunkSize)
	buf := make([]byte, job.ChunkSize)

	for i, want := range job.Chunks {
		offset, length := job.chunkRange(i)
		current := buf[:length]
		// An unreadable chunk is rewritten: writing can repair a bad block.
		if _, err := disk.ReadAt(current, offset); err != nil || Hash(current) != want {
			data := zeros[:length]
			if want != Hash(data) {
				var err error
				if data, err = fetch(offset, length); err != nil {
					return written, fmt.Errorf("fetch chunk %d: %w", i, err)
				}
				if int64(len(data)) != length || Hash(data) != want {
					return written, fmt.Errorf("chunk %d does not match its checksum after the download", i)
				}
			}
			if _, err := disk.WriteAt(data, offset); err != nil {
				return written, fmt.Errorf("write chunk %d: %w", i, err)
			}
			written += length
			changed = append(changed, i)
		}
		progress("writing", i+1, len(job.Chunks))
	}

	if err := disk.Flush(); err != nil {
		return written, fmt.Errorf("flush disk: %w", err)
	}
	for n, i := range changed {
		offset, length := job.chunkRange(i)
		current := buf[:length]
		if _, err := disk.ReadAt(current, offset); err != nil {
			return written, fmt.Errorf("read back chunk %d: %w", i, err)
		}
		if Hash(current) != job.Chunks[i] {
			return written, fmt.Errorf("chunk %d is wrong after writing it, the SD card may be worn out", i)
		}
		progress("checking", n+1, len(changed))
	}
	return written, nil
}

// Hash returns the checksum format used in Job.Chunks.
func Hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
