package flash

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

type memDisk struct {
	data     []byte
	writes   int
	onFlush  func(d *memDisk)
	readFail int64 // offset that can't be read until it is written, -1 for none
}

func (d *memDisk) ReadAt(p []byte, off int64) (int, error) {
	if off == d.readFail {
		return 0, errors.New("bad block")
	}
	return copy(p, d.data[off:]), nil
}

func (d *memDisk) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > int64(len(d.data)) {
		return 0, io.ErrShortWrite
	}
	if off == d.readFail {
		d.readFail = -1
	}
	d.writes++
	return copy(d.data[off:], p), nil
}

func (d *memDisk) Flush() error {
	if d.onFlush != nil {
		d.onFlush(d)
	}
	return nil
}

func jobFor(img []byte, chunk int64) Job {
	j := Job{Disk: "/dev/x", Size: int64(len(img)), ChunkSize: chunk}
	for off := int64(0); off < j.Size; off += chunk {
		j.Chunks = append(j.Chunks, Hash(img[off:min(off+chunk, j.Size)]))
	}
	return j
}

func fetchFrom(img []byte, calls *int) Fetch {
	return func(off, n int64) ([]byte, error) {
		*calls++
		return img[off : off+n], nil
	}
}

func ignore(string, int, int) {}

func TestWritesOnlyWhatDiffers(t *testing.T) {
	// Chunks: same, different, zero over old data, short last chunk.
	img := []byte("aaaabbbb\x00\x00\x00\x00cc")
	disk := &memDisk{data: []byte("aaaaXXXXYYYYZZtail"), readFail: -1}
	calls := 0
	written, err := Write(disk, jobFor(img, 4), fetchFrom(img, &calls), ignore)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(disk.data, append(img, "tail"...)) {
		t.Errorf("disk = %q", disk.data)
	}
	if disk.writes != 3 || written != 10 {
		t.Errorf("writes = %d, bytes = %d, want 3 and 10", disk.writes, written)
	}
	if calls != 2 {
		t.Errorf("fetched %d chunks, want 2: zeros need no download", calls)
	}
}

func TestRewritesUnreadableChunk(t *testing.T) {
	img := []byte("aaaabbbb")
	disk := &memDisk{data: []byte("aaaabbbb"), readFail: 4}
	calls := 0
	if _, err := Write(disk, jobFor(img, 4), fetchFrom(img, &calls), ignore); err != nil {
		t.Fatal(err)
	}
	if disk.writes != 1 {
		t.Errorf("writes = %d, want 1", disk.writes)
	}
}

func TestReportsCardThatLosesData(t *testing.T) {
	img := []byte("aaaabbbb")
	disk := &memDisk{data: make([]byte, 8), readFail: -1, onFlush: func(d *memDisk) { d.data[5] = 'X' }}
	calls := 0
	_, err := Write(disk, jobFor(img, 4), fetchFrom(img, &calls), ignore)
	if err == nil || !strings.Contains(err.Error(), "chunk 1 is wrong after writing") {
		t.Errorf("err = %v", err)
	}
}

func TestDoesNotWriteCorruptDownload(t *testing.T) {
	img := []byte("aaaabbbb")
	disk := &memDisk{data: make([]byte, 8), readFail: -1}
	_, err := Write(disk, jobFor(img, 4), func(_, n int64) ([]byte, error) { return make([]byte, n-1), nil }, ignore)
	if err == nil || disk.writes != 0 {
		t.Errorf("err = %v, writes = %d", err, disk.writes)
	}
}

func TestRefusesInconsistentJob(t *testing.T) {
	job := jobFor([]byte("aaaabbbb"), 4)
	job.Chunks = job.Chunks[:1]
	if _, err := Write(&memDisk{}, job, nil, ignore); err == nil {
		t.Error("a job with missing chunks was accepted")
	}
}
