// Package qemu runs simulated devices. They start from an unchanged disk image, through UEFI like a PC.
package qemu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// Vendor is what the device reports as its manufacturer, to tell it from other virtual machines.
	Vendor = "testbench"
	// HostIP is the address of this computer as the device sees it.
	HostIP = "10.0.2.2"
)

// Config is the hardware of a device.
type Config struct {
	// Arch is arm64 or amd64.
	Arch string `yaml:"arch"`
	// Port on this computer leads to the SSH server of the device.
	Port int `yaml:"port"`
	// Memory is in MB, and Disk in GB. The disk only takes the space that the device has written.
	Memory int `yaml:"memory"`
	Disk   int `yaml:"disk"`
	CPUs   int `yaml:"cpus"`
}

type platform struct {
	program, machine, cpu string
	// firmware lists pairs of the UEFI code and the template for its settings.
	firmware [][2]string
}

// SHARE is the data directory of the installed QEMU.
var platforms = map[string]platform{
	"arm64": {"qemu-system-aarch64", "virt", "cortex-a72", [][2]string{
		{"SHARE/edk2-aarch64-code.fd", "SHARE/edk2-arm-vars.fd"},
		{"/usr/share/AAVMF/AAVMF_CODE.no-secboot.fd", "/usr/share/AAVMF/AAVMF_VARS.fd"},
		{"/usr/share/AAVMF/AAVMF_CODE.fd", "/usr/share/AAVMF/AAVMF_VARS.fd"},
	}},
	"amd64": {"qemu-system-x86_64", "q35", "max", [][2]string{
		{"SHARE/edk2-x86_64-code.fd", "SHARE/edk2-i386-vars.fd"},
		{"/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"},
	}},
}

// Check tells if this computer can run such a device.
func (c Config) Check() error {
	if c.CPUs < 0 {
		return fmt.Errorf("a device can't have %d processor cores", c.CPUs)
	}
	p, ok := platforms[c.Arch]
	if !ok {
		return fmt.Errorf("unknown architecture %q, use arm64 or amd64", c.Arch)
	}
	for _, program := range []string{p.program, "qemu-img"} {
		if _, err := exec.LookPath(program); err != nil {
			return fmt.Errorf("QEMU is not installed: %w", err)
		}
	}
	_, _, err := p.findFirmware()
	return err
}

// DefaultCPUs is 1 for amd64. With more cores, the UEFI firmware rarely hangs after a restart: it waits
// up to 71 minutes for a core that did not start.
func DefaultCPUs(arch string) int {
	if arch == "amd64" {
		return 1
	}
	return 4
}

func (p platform) findFirmware() (code, vars string, err error) {
	program, err := exec.LookPath(p.program)
	if err != nil {
		return "", "", err
	}
	share := filepath.Join(filepath.Dir(program), "..", "share", "qemu")
	for _, pair := range p.firmware {
		code, vars := strings.Replace(pair[0], "SHARE", share, 1), strings.Replace(pair[1], "SHARE", share, 1)
		if exists(code) && exists(vars) {
			return code, vars, nil
		}
	}
	return "", "", fmt.Errorf("the UEFI firmware for %s is missing, install the package for it (Debian: qemu-efi-aarch64 or ovmf)", p.program)
}

// Machine is one simulated device. It goes on running after this program has ended.
type Machine struct {
	Config
	Serial string
	// Dir holds the disk and everything else that belongs to the device.
	Dir string
}

func (m *Machine) file(name string) string { return filepath.Join(m.Dir, name) }

// Console returns the file with the output of the serial console since the last start.
func (m *Machine) Console() string { return m.file("console.log") }

// Flashed tells if the device has a disk.
func (m *Machine) Flashed() bool { return exists(m.file("disk.qcow2")) }

// Flash gives a stopped device a new disk with the image, and new UEFI settings. The disk only stores what
// differs from the image, so the image must stay where it is.
func (m *Machine) Flash(ctx context.Context, rawImage string) error {
	if m.Running() {
		return errors.New("the device is running")
	}
	_, vars, err := platforms[m.Arch].findFirmware()
	if err != nil {
		return err
	}
	if rawImage, err = filepath.Abs(rawImage); err != nil {
		return err
	}
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return err
	}
	settings, err := os.ReadFile(vars)
	if err != nil {
		return err
	}
	if err := os.WriteFile(m.file("uefi.fd"), settings, 0o644); err != nil {
		return err
	}
	info, err := os.Stat(rawImage)
	if err != nil {
		return err
	}
	size := int64(m.Disk) << 30
	if info.Size() > size {
		return fmt.Errorf("the image needs %d GB, but the disk of the device has %d GB", (info.Size()+(1<<30)-1)>>30, m.Disk)
	}
	out, err := exec.CommandContext(ctx, "qemu-img", "create", "-q", "-f", "qcow2", "-F", "raw", "-b", rawImage,
		m.file("disk.qcow2"), strconv.FormatInt(size, 10)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("create the disk: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// Start switches the device on. Root can log in with the keys, one per line.
func (m *Machine) Start(ctx context.Context, keys string) error {
	if !m.Flashed() {
		return errors.New("the device has no system yet, flash an image first")
	}
	p := platforms[m.Arch]
	code, _, err := p.findFirmware()
	if err != nil {
		return err
	}
	logName := m.file("qemu.log")
	output, err := os.Create(logName)
	if err != nil {
		return err
	}
	defer output.Close()
	cmd := exec.Command(p.program, m.arguments(p, accelerator(m.Arch), code, keys)...)
	cmd.Stdout, cmd.Stderr = output, output
	// Ctrl-C in the terminal must not reach the device.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	os.Remove(m.file("qmp.sock")) // Left behind by a crash
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for !m.Running() {
		select {
		case err := <-ended:
			reason, _ := os.ReadFile(logName)
			return fmt.Errorf("QEMU ended: %v: %s", err, bytes.TrimSpace(reason))
		case <-ctx.Done():
			cmd.Process.Kill()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

func (m *Machine) arguments(p platform, accel, code, keys string) []string {
	cpu := p.cpu
	if accel != "tcg" {
		cpu = "host"
	}
	return []string{
		"-name", m.Serial, "-machine", p.machine, "-accel", accel, "-cpu", cpu,
		"-smp", strconv.Itoa(m.CPUs), "-m", strconv.Itoa(m.Memory),
		"-display", "none", "-serial", "file:" + m.Console(),
		"-qmp", "unix:" + escape(m.file("qmp.sock")) + ",server=on,wait=off",
		"-drive", "if=pflash,unit=0,format=raw,readonly=on,file=" + escape(code),
		"-drive", "if=pflash,unit=1,format=raw,file=" + escape(m.file("uefi.fd")),
		"-drive", "if=virtio,format=qcow2,file=" + escape(m.file("disk.qcow2")),
		"-netdev", fmt.Sprintf("user,id=net,hostfwd=tcp:127.0.0.1:%d-:22", m.Port),
		"-device", "virtio-net-pci,netdev=net",
		"-device", "virtio-rng-pci",
		"-smbios", fmt.Sprintf("type=1,manufacturer=%s,product=QEMU %s,serial=%s", Vendor, m.Arch, escape(m.Serial)),
		"-smbios", "type=11,value=" + credential(keys),
	}
}

// credential lets root log in with the keys, without a change to the image. systemd takes this setting
// from the hardware description and writes the file at every start. sshd reads the file in addition to
// authorized_keys, which belongs to the image.
func credential(keys string) string {
	rules := "d /root/.ssh 0700 root root\n" +
		"f+~ /root/.ssh/authorized_keys2 0600 root root - " + base64.StdEncoding.EncodeToString([]byte(keys)) + "\n"
	return "io.systemd.credential.binary:tmpfiles.extra=" + base64.StdEncoding.EncodeToString([]byte(rules))
}

// escape protects a value in the comma separated options of QEMU.
func escape(value string) string { return strings.ReplaceAll(value, ",", ",,") }

// accelerator returns the fast way to run programs of this computer's own architecture, if there is one.
func accelerator(arch string) string {
	if arch == runtime.GOARCH {
		if runtime.GOOS == "darwin" {
			return "hvf"
		}
		if kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
			kvm.Close()
			return "kvm"
		}
	}
	return "tcg"
}

// Running tells if the device is switched on.
func (m *Machine) Running() bool {
	conn, _, err := m.connect()
	if err != nil {
		// Only these two mean that nobody listens. If in doubt, the disk must not be replaced.
		return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED)
	}
	conn.Close()
	return true
}

// busy is how long a running QEMU may refuse a connection.
const busy = 2 * time.Second

// connect opens the control connection. QEMU serves one at a time, and macOS refuses a new one as long as
// QEMU has not noticed the end of the last one. A crash also leaves a socket that refuses, so this only
// waits for a moment.
func (m *Machine) connect() (net.Conn, *json.Decoder, error) {
	end := time.Now().Add(busy)
	for {
		conn, err := net.Dial("unix", m.file("qmp.sock"))
		if err == nil {
			conn.SetDeadline(time.Now().Add(10 * time.Second))
			answers := json.NewDecoder(conn)
			var greeting any
			if err := answers.Decode(&greeting); err != nil {
				conn.Close()
				return nil, nil, fmt.Errorf("control QEMU: %w", err)
			}
			return conn, answers, nil
		}
		if errors.Is(err, fs.ErrNotExist) || time.Now().After(end) {
			return nil, nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Cut switches the device off at once, like pulling the plug.
func (m *Machine) Cut(ctx context.Context) error {
	if !m.Running() {
		return nil
	}
	if err := m.command("quit", ""); err != nil {
		return err
	}
	return m.waitOff(ctx)
}

// Stop shuts the system down first. If that takes longer than ctx allows, it pulls the plug.
func (m *Machine) Stop(ctx context.Context) error {
	if !m.Running() {
		return nil
	}
	if err := m.command("system_powerdown", ""); err != nil {
		return err
	}
	if m.waitOff(ctx) == nil {
		return nil
	}
	last, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return m.Cut(last)
}

func (m *Machine) waitOff(ctx context.Context) error {
	for m.Running() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the device did not switch off: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// StopAtRestart lets a running device switch off instead of restarting, and waits for that.
func (m *Machine) StopAtRestart(ctx context.Context) error {
	if err := m.command("set-action", `,"arguments":{"reboot":"shutdown"}`); err != nil {
		return err
	}
	return m.waitOff(ctx)
}

// Wipe overwrites a part of the disk with zeros. The device must be off.
func (m *Machine) Wipe(ctx context.Context, offset, length int64) error {
	if m.Running() {
		return errors.New("the device is running")
	}
	out, err := exec.CommandContext(ctx, "qemu-io", "-f", "qcow2", "-c", fmt.Sprintf("write -z %d %d", offset, length),
		m.file("disk.qcow2")).CombinedOutput()
	// Older versions end with success after an error.
	if err != nil || !bytes.Contains(out, []byte("wrote ")) {
		return fmt.Errorf("change the disk: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// command uses the control protocol of QEMU, QMP. arguments is the rest of the JSON object.
func (m *Machine) command(name, arguments string) error {
	conn, answers, err := m.connect()
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, command := range []string{"qmp_capabilities", name} {
		rest := ""
		if command == name {
			rest = arguments
		}
		if _, err := fmt.Fprintf(conn, `{"execute":%q%s}`, command, rest); err != nil {
			return fmt.Errorf("control QEMU: %w", err)
		}
		for {
			var answer struct {
				Return any
				Error  *struct{ Desc string }
				Event  string
			}
			err := answers.Decode(&answer)
			if errors.Is(err, io.EOF) && name == "quit" && command == name {
				return nil
			}
			if err != nil {
				return fmt.Errorf("control QEMU: %w", err)
			}
			if answer.Error != nil {
				return fmt.Errorf("QEMU refuses %s: %s", command, answer.Error.Desc)
			}
			if answer.Event == "" {
				break
			}
		}
	}
	return nil
}

func exists(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}
