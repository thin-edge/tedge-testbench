package qemu

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fake installs a QEMU that only answers on the control socket, and keeps running until it is told to quit.
func fake(t *testing.T) *Machine {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("needs python3")
	}
	root := t.TempDir()
	write := func(name, text string, mode os.FileMode) {
		name = filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("bin/qemu-img", "#!/bin/sh\nfor last; do :; done\necho \"$last\" >disk.qcow2\n", 0o755)
	write("bin/qemu-system-aarch64", `#!/usr/bin/env python3
import json, os, socket, sys
if os.path.exists("broken"):
    sys.exit("port is in use")
s = socket.socket(socket.AF_UNIX)
s.bind("qmp.sock")
s.listen()
while True:
    c, _ = s.accept()
    f = c.makefile("rw")
    def say(x):
        f.write(json.dumps(x) + "\n"); f.flush()
    try:
        say({"QMP": {}})
        text = ""
        while True:
            x = c.recv(1).decode()
            if not x:
                break
            text += x
            if x != "}":
                continue
            try:
                command, text = json.loads(text)["execute"], ""
            except ValueError:
                continue # The end of an inner object
            say({"event": "SOMETHING"})
            say({"return": {}})
            if command in ("quit", "set-action") or command == "system_powerdown" and not os.path.exists("hangs"):
                os.remove("qmp.sock")
                sys.exit()
    except OSError:
        pass
`, 0o755)
	write("share/qemu/edk2-aarch64-code.fd", "code", 0o644)
	write("share/qemu/edk2-arm-vars.fd", "vars", 0o644)
	write("image.img", "image", 0o644)
	t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
	// A short path, because the one of a socket is limited to about 100 characters.
	write("device/.keep", "", 0o644)
	t.Chdir(filepath.Join(root, "device"))
	m := &Machine{Config: Config{Arch: "arm64", Port: 2201, Memory: 1024, Disk: 16, CPUs: 2}, Serial: "s1", Dir: "."}
	t.Cleanup(func() { m.Cut(context.Background()) })
	return m
}

func TestFlashStartAndStop(t *testing.T) {
	m := fake(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.Start(ctx, "key"); err == nil || !strings.Contains(err.Error(), "flash an image first") {
		t.Errorf("start without a disk: %v", err)
	}
	if err := m.Flash(ctx, "../image.img"); err != nil {
		t.Fatal(err)
	}
	if size, _ := os.ReadFile("disk.qcow2"); strings.TrimSpace(string(size)) != "17179869184" {
		t.Errorf("disk size = %q", size)
	}
	if err := m.Start(ctx, "key"); err != nil {
		t.Fatal(err)
	}
	if err := m.Flash(ctx, "../image.img"); err == nil {
		t.Error("the disk of a running device was replaced")
	}
	if err := m.Stop(ctx); err != nil || m.Running() {
		t.Errorf("stop: %v", err)
	}
}

func TestChangesTheDiskOnlyWhileTheDeviceIsOff(t *testing.T) {
	m := fake(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := os.WriteFile("../bin/qemu-io", []byte("#!/bin/sh\necho \"$4\" >wiped; echo wrote 512/512 bytes\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.Flash(ctx, "../image.img"); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "key"); err != nil {
		t.Fatal(err)
	}
	if err := m.Wipe(ctx, 1024, 512); err == nil {
		t.Error("the disk of a running device was changed")
	}
	if err := m.StopAtRestart(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Wipe(ctx, 1024, 512); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile("wiped"); string(got) != "write -z 1024 512\n" {
		t.Errorf("command = %q", got)
	}
}

func TestPullsThePlugIfTheSystemHangs(t *testing.T) {
	m := fake(t)
	os.WriteFile("hangs", nil, 0o644)
	if err := m.Flash(context.Background(), "../image.img"); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background(), "key"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := m.Stop(ctx); err != nil || m.Running() {
		t.Errorf("stop: %v", err)
	}
}

func TestABusyDeviceIsNotTakenForSwitchedOff(t *testing.T) {
	m := fake(t)
	// A socket without a listener refuses connections, like the one of a busy QEMU on macOS.
	socket, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(socket)
	if err := syscall.Bind(socket, &syscall.SockaddrUnix{Name: "qmp.sock"}); err != nil {
		t.Fatal(err)
	}
	if m.Running() {
		t.Error("a socket that nobody listens on counts as running")
	}
	time.AfterFunc(300*time.Millisecond, func() {
		syscall.Listen(socket, 1)
		if conn, _, err := syscall.Accept(socket); err == nil {
			syscall.Write(conn, []byte(`{"QMP": {}}`))
			syscall.Close(conn)
		}
	})
	if !m.Running() {
		t.Error("a busy device counts as switched off")
	}
	os.Remove("qmp.sock")
}

func TestReportsWhyQEMUDoesNotStart(t *testing.T) {
	m := fake(t)
	os.WriteFile("broken", nil, 0o644)
	if err := m.Flash(context.Background(), "../image.img"); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background(), "key"); err == nil || !strings.Contains(err.Error(), "port is in use") {
		t.Errorf("err = %v", err)
	}
}

func TestRefusesAnImageThatIsLargerThanTheDisk(t *testing.T) {
	m := fake(t)
	m.Disk = 1
	if err := os.Truncate("../image.img", 3<<30); err != nil {
		t.Fatal(err)
	}
	if err := m.Flash(context.Background(), "../image.img"); err == nil || !strings.Contains(err.Error(), "needs 3 GB") {
		t.Errorf("err = %v", err)
	}
}

func TestPassesKeysAndSerialNumber(t *testing.T) {
	m := &Machine{Config: Config{Arch: "amd64", Port: 2205, Memory: 512, CPUs: 1}, Serial: "s1", Dir: "a,b"}
	args := m.arguments(platforms["amd64"], "tcg", "code.fd", "ssh-ed25519 AAAA me\n")
	for _, want := range []string{
		"type=1,manufacturer=testbench,product=QEMU amd64,serial=s1",
		"user,id=net,hostfwd=tcp:127.0.0.1:2205-:22",
		"if=virtio,format=qcow2,file=a,,b/disk.qcow2",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("%q is missing in %q", want, args)
		}
	}
	_, encoded, _ := strings.Cut(args[len(args)-1], "tmpfiles.extra=")
	rules, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(rules))
	if key, _ := base64.StdEncoding.DecodeString(fields[len(fields)-1]); string(key) != "ssh-ed25519 AAAA me\n" {
		t.Errorf("rules = %s", rules)
	}
}
