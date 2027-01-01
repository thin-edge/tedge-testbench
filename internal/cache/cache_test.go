package cache

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestDeletesTheOldestUntilTheNewFileFits(t *testing.T) {
	c := newCache(t)
	c.Max = 100
	oldest := download(t, c, "asset-1", 30, 3)
	middle := unpacked(t, c, "00000000000000aa", 30, 2)
	newest := download(t, c, "artifact-2", 30, 1)

	c.MakeRoom(30)

	check(t, []string{middle, newest}, []string{oldest})
}

func TestDeletesNothingWithinTheLimits(t *testing.T) {
	c := newCache(t)
	c.Max = 100
	file := download(t, c, "asset-1", 50, 3)

	c.MakeRoom(50)

	check(t, []string{file}, nil)
}

func TestKeepsSpaceFreeOnTheDisk(t *testing.T) {
	c := newCache(t)
	c.MinFree = 50
	oldest := download(t, c, "asset-1", 30, 3)
	newest := download(t, c, "asset-2", 30, 1)
	c.free = func(string) (int64, error) {
		if _, err := os.Stat(oldest); err == nil {
			return 40, nil
		}
		return 70, nil
	}

	c.MakeRoom(20)

	check(t, []string{newest}, []string{oldest})
}

func TestKeepsWhatAnotherTestbenchUses(t *testing.T) {
	c := newCache(t)
	c.Max = 1
	used := download(t, c, "asset-1", 30, 3)
	image := unpacked(t, c, "00000000000000aa", 30, 2)
	named := download(t, c, "asset-3", 30, 2)
	unused := download(t, c, "asset-2", 30, 1)
	other := &Cache{Downloads: c.Downloads, Images: c.Images}
	if err := other.UseDownload(filepath.Dir(used)); err != nil {
		t.Fatal(err)
	}
	if err := other.UseImage(image[:len(image)-len(".img")] + ".json"); err != nil {
		t.Fatal(err)
	}
	if err := other.UseFile(named); err != nil {
		t.Fatal(err)
	}

	c.MakeRoom(0)

	check(t, []string{used, image, named}, []string{unused})
}

func TestUsingSomethingMakesItTheNewest(t *testing.T) {
	c := newCache(t)
	c.Max = 40
	again := download(t, c, "asset-1", 30, 3)
	other := download(t, c, "asset-2", 30, 1)
	earlier := &Cache{Downloads: c.Downloads, Images: c.Images}
	if err := earlier.UseDownload(filepath.Dir(again)); err != nil {
		t.Fatal(err)
	}
	for _, file := range earlier.used { // That program has ended
		file.Close()
	}

	c.MakeRoom(0)

	check(t, []string{again}, []string{other})
}

func TestKeepsTheImageOfASimulatedDevice(t *testing.T) {
	c := newCache(t)
	c.Max = 1
	needed := unpacked(t, c, "00000000000000aa", 30, 3)
	unneeded := unpacked(t, c, "00000000000000bb", 30, 1)
	disk(t, c, needed)

	c.MakeRoom(0)

	check(t, []string{needed, needed[:len(needed)-len(".img")] + ".json"}, []string{unneeded, unneeded[:len(unneeded)-len(".img")] + ".json"})
}

func TestDeletesNothingIfTheDiskOfASimulatedDeviceIsUnreadable(t *testing.T) {
	c := newCache(t)
	c.Max = 1
	image := unpacked(t, c, "00000000000000aa", 30, 3)
	write(t, filepath.Join(c.Machines, "qemu-1", "disk.qcow2"), 100)

	c.MakeRoom(0)

	check(t, []string{image}, nil)
}

func TestLeavesOtherFilesAlone(t *testing.T) {
	c := newCache(t)
	c.Max = 1
	files := []string{
		filepath.Join(c.Downloads, "holiday.jpg"),
		filepath.Join(c.Downloads, "a", "b", "c", "letter.pdf"),
		filepath.Join(c.Images, "my.img"),
	}
	for _, file := range files {
		write(t, file, 30)
	}

	c.MakeRoom(0)

	check(t, files, nil)
}

func TestWhatIsInUseStaysWhileOthersCleanUp(t *testing.T) {
	c := newCache(t)
	dir := filepath.Join(c.Downloads, "o", "r", "asset-1")
	var all sync.WaitGroup
	for range 8 {
		all.Add(2)
		go func() {
			defer all.Done()
			for range 50 {
				user := &Cache{Downloads: c.Downloads, Images: c.Images}
				if err := user.UseDownload(dir); err != nil {
					t.Error(err)
					return
				}
				name := filepath.Join(dir, "file")
				if err := os.WriteFile(name, []byte("content"), 0o644); err != nil {
					t.Error(err)
				}
				if _, err := os.Stat(name); err != nil {
					t.Error(err)
				}
				user.used[0].Close()
			}
		}()
		go func() {
			defer all.Done()
			for range 50 {
				cleaner := &Cache{Downloads: c.Downloads, Images: c.Images, Max: 1}
				items, err := cleaner.items()
				if err != nil {
					t.Error(err)
				}
				for _, i := range items {
					if _, err := i.delete(); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	all.Wait()
}

func newCache(t *testing.T) *Cache {
	dir := t.TempDir()
	return &Cache{Downloads: filepath.Join(dir, "downloads"), Images: filepath.Join(dir, "images"), Machines: filepath.Join(dir, "qemu")}
}

func write(t *testing.T, name string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func age(t *testing.T, name string, days int) {
	t.Helper()
	last := time.Now().AddDate(0, 0, -days)
	if err := os.Chtimes(name, last, last); err != nil {
		t.Fatal(err)
	}
}

func download(t *testing.T, c *Cache, name string, size, days int) string {
	t.Helper()
	file := filepath.Join(c.Downloads, "owner", "repo", name, "x.img.xz")
	write(t, file, size)
	age(t, filepath.Dir(file), days)
	return file
}

func unpacked(t *testing.T, c *Cache, hash string, size, days int) string {
	t.Helper()
	file := filepath.Join(c.Images, hash+".img")
	write(t, file, size)
	write(t, filepath.Join(c.Images, hash+".json"), 0)
	age(t, filepath.Join(c.Images, hash+".json"), days)
	return file
}

// disk writes the start of a QCOW2 file.
func disk(t *testing.T, c *Cache, image string) {
	t.Helper()
	header := binary.BigEndian.AppendUint32(nil, 0x514649fb)
	header = binary.BigEndian.AppendUint32(header, 3)
	header = binary.BigEndian.AppendUint64(header, 200)
	header = binary.BigEndian.AppendUint32(header, uint32(len(image)))
	header = slices.Concat(header, make([]byte, 200-len(header)), []byte(image))
	name := filepath.Join(c.Machines, "qemu-1", "disk.qcow2")
	write(t, name, 0)
	if err := os.WriteFile(name, header, 0o644); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, kept, deleted []string) {
	t.Helper()
	for _, name := range kept {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("should have been kept: %v", err)
		}
	}
	for _, name := range deleted {
		if _, err := os.Stat(name); err == nil {
			t.Errorf("%s should have been deleted", name)
		}
	}
}
