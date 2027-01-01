// Package cache deletes old downloads and unpacked images before they fill the disk.
package cache

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Cache holds what can be downloaded or unpacked again. A nil Cache never deletes anything.
type Cache struct {
	// Downloads has a directory OWNER/REPO/asset-ID or OWNER/REPO/artifact-ID for each download.
	Downloads string
	// Images has the files HASH.img and HASH.json for each unpacked image.
	Images string
	// Machines has a directory for each simulated device. Their disks need the unpacked image that
	// they were made from.
	Machines string
	// Max is how many bytes Downloads and Images may use together, 0 for no limit.
	Max int64
	// MinFree is how many bytes stay free on the disk, 0 for no limit.
	MinFree int64

	free func(dir string) (int64, error) // Replaced in tests
	used []*os.File
}

var (
	downloadName = regexp.MustCompile(`^(asset|artifact)-\d+$`)
	imageName    = regexp.MustCompile(`^[0-9a-f]{16}\.(img|json)$`)
)

// item is deleted as a whole.
type item struct {
	name string
	// marker is locked while the item is in use, and its time says when it was used last. The time
	// of a downloaded file can't say that, because the name of its unpacked image depends on it.
	marker string
	files  []string
	size   int64
	last   time.Time
}

// UseDownload creates the directory of a download and protects it until the program ends.
func (c *Cache) UseDownload(dir string) error {
	return c.use(dir, func() error { return os.MkdirAll(dir, 0o755) })
}

// UseImage creates the JSON file of an unpacked image and protects both until the program ends.
func (c *Cache) UseImage(list string) error {
	return c.use(list, func() error {
		if err := os.MkdirAll(filepath.Dir(list), 0o755); err != nil {
			return err
		}
		file, err := os.OpenFile(list, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		return file.Close()
	})
}

// UseFile protects a file that someone named directly, if it is one of the downloads.
func (c *Cache) UseFile(path string) error {
	if c == nil {
		return nil
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return err
	}
	root, err := filepath.Abs(c.Downloads)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || !downloadName.MatchString(filepath.Base(dir)) || strings.Count(rel, string(filepath.Separator)) != 2 || strings.HasPrefix(rel, "..") {
		return nil
	}
	return c.UseDownload(dir)
}

func (c *Cache) use(marker string, create func() error) error {
	if c == nil {
		return create()
	}
	for {
		if err := create(); err != nil {
			return err
		}
		file, err := os.Open(marker)
		if errors.Is(err, fs.ErrNotExist) {
			continue // Deleted by another testbench just now
		}
		if err != nil {
			return err
		}
		if err := lock(file, unix.LOCK_SH); err != nil {
			// Without locks, delete fails too, so nothing is at risk.
			file.Close()
			log.Printf("cleanup: lock %s: %v", marker, err)
			return nil
		}
		// Another testbench may have deleted it before this one got the lock.
		if !current(file, marker) {
			file.Close()
			continue
		}
		c.used = append(c.used, file) // Keeps the lock
		now := time.Now()
		return os.Chtimes(marker, now, now)
	}
}

func current(file *os.File, name string) bool {
	opened, err := file.Stat()
	if err != nil {
		return false
	}
	named, err := os.Stat(name)
	return err == nil && os.SameFile(opened, named)
}

func lock(file *os.File, how int) error {
	for {
		if err := unix.Flock(int(file.Fd()), how); err != unix.EINTR {
			return err
		}
	}
}

// MakeRoom deletes what was not used for the longest time, until the given number of bytes fits into
// the limits. It only warns about problems, because the space may be enough anyway.
func (c *Cache) MakeRoom(need int64) {
	if c == nil || c.Max <= 0 && c.MinFree <= 0 {
		return
	}
	if err := c.makeRoom(need); err != nil {
		log.Printf("cleanup: %v", err)
	}
}

func (c *Cache) makeRoom(need int64) error {
	items, err := c.items()
	if err != nil {
		return err
	}
	var size int64
	for _, i := range items {
		size += i.size
	}
	missing := func() (int64, error) {
		var over int64
		if c.Max > 0 {
			over = size + need - c.Max
		}
		if c.MinFree > 0 {
			free, err := c.freeSpace()
			if err != nil {
				return 0, err
			}
			over = max(over, need+c.MinFree-free)
		}
		return over, nil
	}
	over, err := missing()
	if err != nil || over <= 0 {
		return err
	}
	if items, err = c.unneeded(items); err != nil {
		return err
	}
	slices.SortFunc(items, func(a, b item) int {
		return cmp.Or(a.last.Compare(b.last), cmp.Compare(a.name, b.name))
	})
	for _, i := range items {
		deleted, err := i.delete()
		if err != nil {
			return err
		}
		if !deleted {
			continue
		}
		log.Printf("cleanup: deleted %s (%s, last used %s)", i.name, gigabytes(i.size), i.last.Format("2006-01-02 15:04"))
		size -= i.size
		if over, err = missing(); err != nil || over <= 0 {
			return err
		}
	}
	return fmt.Errorf("%s more than the limits allow, but everything else is in use", gigabytes(over))
}

func gigabytes(size int64) string { return fmt.Sprintf("%.1f GB", float64(size)/(1<<30)) }

// items lists only names that testbench gives, because the directories may hold other files too.
func (c *Cache) items() ([]item, error) {
	var items []item
	dirs, err := filepath.Glob(filepath.Join(c.Downloads, "*", "*", "*"))
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if !downloadName.MatchString(filepath.Base(dir)) {
			continue
		}
		files, err := filepath.Glob(filepath.Join(dir, "*"))
		if err != nil {
			return nil, err
		}
		i := item{name: dir, marker: dir, files: files}
		if i.measure() {
			items = append(items, i)
		}
	}

	entries, err := os.ReadDir(c.Images)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		base := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if !imageName.MatchString(e.Name()) || seen[base] {
			continue
		}
		seen[base] = true
		path := filepath.Join(c.Images, base)
		i := item{name: path + ".img", marker: path + ".json", files: []string{path + ".img"}}
		if i.measure() {
			items = append(items, i)
		}
	}
	return items, nil
}

// measure returns false if there is nothing to delete.
func (i *item) measure() bool {
	found := false
	for _, name := range append([]string{i.marker}, i.files...) {
		info, err := os.Lstat(name)
		if err != nil {
			continue // Another testbench can delete files at any time
		}
		found = true
		if !info.IsDir() {
			i.size += info.Size()
		}
		if name == i.marker || i.last.IsZero() {
			i.last = info.ModTime()
		}
	}
	return found
}

// unneeded leaves out the images that disks of simulated devices are based on.
func (c *Cache) unneeded(items []item) ([]item, error) {
	disks, err := filepath.Glob(filepath.Join(c.Machines, "*", "disk.qcow2"))
	if err != nil {
		return nil, err
	}
	var needed []fs.FileInfo
	for _, disk := range disks {
		name, err := backing(disk)
		if err != nil {
			return nil, fmt.Errorf("nothing deleted, because a simulated device may need it: read %s: %w", disk, err)
		}
		if info, err := os.Stat(name); err == nil {
			needed = append(needed, info)
		}
	}
	return slices.DeleteFunc(items, func(i item) bool {
		info, err := os.Stat(i.name)
		return err == nil && slices.ContainsFunc(needed, func(n fs.FileInfo) bool { return os.SameFile(n, info) })
	}), nil
}

// backing reads from the header of a QCOW2 file which image it is based on.
func backing(disk string) (string, error) {
	file, err := os.Open(disk)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var header struct {
		Magic, Version uint32
		Offset         uint64
		Size           uint32
	}
	if err := binary.Read(file, binary.BigEndian, &header); err != nil {
		return "", err
	}
	if header.Magic != 0x514649fb || header.Size > 1023 {
		return "", errors.New("not a QCOW2 file")
	}
	name := make([]byte, header.Size)
	if _, err := file.ReadAt(name, int64(header.Offset)); err != nil && err != io.EOF {
		return "", err
	}
	return string(name), nil
}

// delete returns false if a testbench uses the item.
func (i item) delete() (bool, error) {
	marker, err := os.Open(i.marker)
	switch {
	case err == nil:
		defer marker.Close()
		if err := lock(marker, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			if err == unix.EWOULDBLOCK {
				return false, nil
			}
			return false, fmt.Errorf("lock %s: %w", i.marker, err)
		}
		if !current(marker, i.marker) {
			return false, nil
		}
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	// The marker goes last, so that nobody starts to use the rest meanwhile.
	for _, name := range append(slices.Clone(i.files), i.marker) {
		if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}

// freeSpace asks for the directory with the images, or the next one above it that exists.
func (c *Cache) freeSpace() (int64, error) {
	dir, err := filepath.Abs(c.Images)
	if err != nil {
		return 0, err
	}
	for dir != filepath.Dir(dir) {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		dir = filepath.Dir(dir)
	}
	if c.free != nil {
		return c.free(dir)
	}
	var s unix.Statfs_t
	if err := unix.Statfs(dir, &s); err != nil {
		return 0, fmt.Errorf("free space of %s: %w", dir, err)
	}
	return int64(s.Bavail) * int64(s.Bsize), nil
}
