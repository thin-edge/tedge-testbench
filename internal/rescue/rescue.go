// Package rescue puts together the files that a Raspberry Pi 5 loads over TFTP.
package rescue

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// firmwareCommit is tag 1.20260915 of github.com/raspberrypi/firmware.
const firmwareCommit = "6f0881cba8bea8ec24956a5718714730e9936ec5"

// firmwareFiles lists what the bootloader asks for, with sha256 checksums. The drivers for the
// network and the SD card are built into this kernel, so the rescue system needs no modules.
var firmwareFiles = map[string]string{
	"kernel_2712.img":          "6efbcb3e7ba6687424dda8ba44ba151d6c76533a74cf3e1437156c85f68e9975",
	"bcm2712-rpi-5-b.dtb":      "a5165cb562035f479ea9f5a81cedf7b6596ea32a0598608c4dc3b77ada909c60",
	"bcm2712d0-rpi-5-b.dtb":    "4082ebf6aa3203728e6d58449a8162550d06f76b994f590605aaa8638128c6a1",
	"overlays/bcm2712d0.dtbo":  "b73210c9256ff4b4963365f9acc49c0f7449f17eeddf21355e23dd011da899ec",
	"overlays/overlay_map.dtb": "2d4617de880e377a6a63ee1a642ec69b22700ed1b74d0e89bc5e7653b333121a",
}

const configTxt = `# Written by ab-lab
arm_64bit=1
kernel=kernel_2712.img
initramfs rescue.cpio.gz followkernel
enable_uart=1
`

// Build fills dir with the firmware files, the configuration and an initramfs that holds only
// the given static arm64 program as /init.
func Build(dir, initProgram string) error {
	for name, sum := range firmwareFiles {
		if err := download(filepath.Join(dir, name), name, sum); err != nil {
			return err
		}
	}
	program, err := os.ReadFile(initProgram)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.txt"), []byte(configTxt), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "rescue.cpio.gz"), initramfs(program), 0o644)
}

// Cmdline is the kernel command line. The kernel gets its address by DHCP before /init starts.
func Cmdline(hostURL string) string {
	return "console=tty1 console=ttyAMA10,115200 ip=dhcp panic=10 ab_lab.host=" + hostURL + "\n"
}

func download(path, name, sum string) error {
	if data, err := os.ReadFile(path); err == nil && checksum(data) == sum {
		return nil
	}
	url := "https://raw.githubusercontent.com/raspberrypi/firmware/" + firmwareCommit + "/boot/" + name
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if got := checksum(data); got != sum {
		return fmt.Errorf("download %s: checksum is %s, want %s", url, got, sum)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// initramfs returns a compressed cpio archive in the "newc" format of the Linux kernel.
func initramfs(program []byte) []byte {
	var out bytes.Buffer
	zip := gzip.NewWriter(&out)
	add := func(inode int, name string, mode, major, minor int, data []byte) {
		fmt.Fprintf(zip, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
			inode, mode, 0, 0, 1, 0, len(data), 0, 0, major, minor, len(name)+1, 0)
		// Name and data are each padded to 4 bytes, counting the 110 byte header.
		fmt.Fprint(zip, name, "\x00")
		zip.Write(make([]byte, pad(110+len(name)+1)))
		zip.Write(data)
		zip.Write(make([]byte, pad(len(data))))
	}
	for i, dir := range []string{"dev", "proc", "sys"} {
		add(i+1, dir, 0o040755, 0, 0, nil)
	}
	// Both must exist before /init can mount /dev: a Go program exits at once without /dev/null, and
	// the kernel opens /dev/console for its output.
	add(4, "dev/console", 0o020600, 5, 1, nil)
	add(5, "dev/null", 0o020666, 1, 3, nil)
	add(6, "init", 0o100755, 0, 0, program)
	add(0, "TRAILER!!!", 0, 0, 0, nil)
	zip.Close()
	return out.Bytes()
}

func pad(n int) int { return (4 - n%4) % 4 }
