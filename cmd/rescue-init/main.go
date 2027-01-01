//go:build linux

// Command rescue-init is the only program in the rescue system. The kernel starts it as /init.
// It asks the host for a flash job, writes the SD card, reports the result and restarts the
// device. Every failure also ends in a restart, because nobody is there to press a button.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/thin-edge/tedge-testbench/internal/flash"
)

const (
	// The hardware can't count further than about 16 seconds.
	watchdogSeconds = 15
	discardStep     = 256 << 20
	// The start of the space behind the image is erased with zeros as well. Images create their data
	// partition there on first boot, and an old file system at that place could be picked up again.
	wipeSize = 16 << 20
)

func main() {
	err := run()
	if err != nil {
		say("failed: %v", err)
		time.Sleep(5 * time.Second)
	}
	unix.Sync()
	if err := unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART); err != nil {
		say("restart: %v", err)
	}
	// Reached only if the restart failed. The watchdog resets the device.
	select {}
}

func run() error {
	for _, m := range []struct{ kind, dir string }{{"proc", "/proc"}, {"sysfs", "/sys"}, {"devtmpfs", "/dev"}} {
		if err := unix.Mount(m.kind, m.dir, m.kind, 0, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("mount %s: %w", m.dir, err)
		}
	}
	dog := startWatchdog()

	host, err := kernelArg("testbench.host")
	if err != nil {
		return err
	}
	serial, err := os.ReadFile("/proc/device-tree/serial-number")
	if err != nil {
		return err
	}
	c := &client{host: host, serial: strings.TrimRight(string(serial), "\x00\n"), dog: dog}
	// Shorter than the watchdog, so that a stuck request is tried again instead.
	c.http.Timeout = 10 * time.Second

	job, err := c.job()
	if err != nil {
		return err
	}
	written, err := c.flash(job)
	result := flash.Result{Serial: c.serial, Written: written}
	if err != nil {
		result.Error = err.Error()
	}
	body, jsonErr := json.Marshal(result)
	if jsonErr != nil {
		return jsonErr
	}
	// The host must know the result before the restart, otherwise it would flash the card again.
	return errors.Join(err, c.retry(func() error { return c.post("/result", body) }))
}

type client struct {
	host   string
	serial string
	http   http.Client
	dog    *os.File
}

func (c *client) job() (flash.Job, error) {
	var job flash.Job
	err := c.retry(func() error {
		data, err := c.get("/job?serial="+c.serial, "", http.StatusOK)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, &job)
	})
	return job, err
}

func (c *client) flash(job flash.Job) (int64, error) {
	disk, err := openDisk(job.Disk)
	if err != nil {
		return 0, err
	}
	defer disk.Close()
	size, err := disk.size()
	if err != nil {
		return 0, err
	}
	if size < job.Size {
		return 0, fmt.Errorf("%s has %d bytes, but the image needs %d", job.Disk, size, job.Size)
	}
	c.log(fmt.Sprintf("flashing %s: image %d MiB, disk %d MiB", job.Disk, job.Size>>20, size>>20))

	if err := c.wipeBehind(disk, job.Size, size); err != nil {
		return 0, err
	}
	last := ""
	written, err := flash.Write(disk, job, c.fetch, func(step string, done, total int) {
		c.kick()
		if line := fmt.Sprintf("%s %d%%", step, done*10/total*10); line != last {
			last = line
			c.log(line)
		}
	})
	if err == nil {
		c.log(fmt.Sprintf("done, %d MiB had to be written", written>>20))
	}
	return written, err
}

func (c *client) wipeBehind(disk *blockDevice, start, end int64) error {
	for offset := start; offset < end; offset += discardStep {
		c.kick()
		if err := disk.discard(offset, min(discardStep, end-offset)); err != nil {
			c.log(fmt.Sprintf("the disk can't discard blocks, going on without: %v", err))
			break
		}
	}
	if _, err := disk.WriteAt(make([]byte, min(wipeSize, end-start)), start); err != nil {
		return fmt.Errorf("wipe the space behind the image: %w", err)
	}
	return nil
}

func (c *client) fetch(offset, length int64) ([]byte, error) {
	var data []byte
	err := c.retry(func() (err error) {
		data, err = c.get("/image", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1), http.StatusPartialContent)
		return err
	})
	return data, err
}

// retry bridges short network problems. The switch port may also need some seconds after link-up.
func (c *client) retry(call func() error) error {
	var err error
	for range 10 {
		c.kick()
		if err = call(); err == nil {
			return nil
		}
		say("%v, trying again", err)
		time.Sleep(3 * time.Second)
	}
	return err
}

func (c *client) get(path, byteRange string, want int) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, c.host+path, nil)
	if err != nil {
		return nil, err
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("GET %s: %s: %s", path, resp.Status, bytes.TrimSpace(data[:min(len(data), 200)]))
	}
	return data, nil
}

func (c *client) post(path string, body []byte) error {
	resp, err := c.http.Post(c.host+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s: %s", path, resp.Status)
	}
	return nil
}

// log shows a line on the console and on the host. Losing one on the host is harmless.
func (c *client) log(line string) {
	say("%s", line)
	if err := c.post("/log", []byte(line)); err != nil {
		say("send log line: %v", err)
	}
}

func (c *client) kick() {
	if c.dog != nil {
		if _, err := c.dog.Write([]byte{1}); err != nil {
			say("watchdog: %v", err)
		}
	}
}

// startWatchdog returns nil if there is no watchdog. Flashing works without one, a hang just
// needs a hand on the power plug then.
func startWatchdog() *os.File {
	dog, err := os.OpenFile("/dev/watchdog", os.O_WRONLY, 0)
	if err != nil {
		say("no watchdog: %v", err)
		return nil
	}
	if err := unix.IoctlSetPointerInt(int(dog.Fd()), unix.WDIOC_SETTIMEOUT, watchdogSeconds); err != nil {
		say("set watchdog timeout: %v", err)
	}
	return dog
}

func kernelArg(name string) (string, error) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return "", err
	}
	for _, arg := range strings.Fields(string(cmdline)) {
		if value, ok := strings.CutPrefix(arg, name+"="); ok {
			return value, nil
		}
	}
	return "", fmt.Errorf("kernel argument %s is missing", name)
}

func say(format string, args ...any) {
	fmt.Printf("rescue: "+format+"\n", args...)
}

type blockDevice struct{ *os.File }

// openDisk waits for the disk, because the kernel may find the SD card after it starts /init.
// O_EXCL makes the kernel refuse a disk that is in use.
func openDisk(path string) (*blockDevice, error) {
	var file *os.File
	var err error
	for range 10 {
		if file, err = os.OpenFile(path, os.O_RDWR|unix.O_EXCL, 0); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeDevice == 0 {
		return nil, fmt.Errorf("%s is not a disk", path)
	}
	return &blockDevice{file}, nil
}

func (d *blockDevice) size() (int64, error) {
	return d.Seek(0, io.SeekEnd)
}

// WriteAt waits for the medium. Otherwise gigabytes pile up in memory, and writing them all at the
// end takes longer than the watchdog allows.
func (d *blockDevice) WriteAt(p []byte, offset int64) (int, error) {
	n, err := d.File.WriteAt(p, offset)
	if err != nil {
		return n, err
	}
	return n, d.Sync()
}

func (d *blockDevice) discard(offset, length int64) error {
	span := [2]uint64{uint64(offset), uint64(length)}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, d.Fd(), unix.BLKDISCARD, uintptr(unsafe.Pointer(&span)))
	if errno != 0 {
		return errno
	}
	return nil
}

func (d *blockDevice) Flush() error {
	if err := d.Sync(); err != nil {
		return err
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, d.Fd(), unix.BLKFLSBUF, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
