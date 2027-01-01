package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/abtest"
	"github.com/thin-edge/tedge-testbench/internal/device"
	"github.com/thin-edge/tedge-testbench/internal/discover"
	"github.com/thin-edge/tedge-testbench/internal/qemu"
	"github.com/thin-edge/tedge-testbench/internal/targets"
)

// firstPort is the SSH port of the first simulated device on this computer.
const firstPort = 2201

// machinesDir has a directory for each simulated device.
var machinesDir = filepath.Join("build", "qemu")

// machine returns the simulated device of a target, or nil for a real one.
func machine(t targets.Target) *qemu.Machine {
	if t.QEMU == nil {
		return nil
	}
	return &qemu.Machine{Config: *t.QEMU, Serial: t.Serial, Dir: filepath.Join(machinesDir, t.Serial)}
}

// setupQEMU adds a simulated device to the list and flashes the first image, if there is one.
func (l *lab) setupQEMU(ctx context.Context, config qemu.Config) error {
	if l.target != "" || l.serial != "" {
		return errors.New("use either --qemu or --device")
	}
	if err := config.Check(); err != nil {
		return err
	}
	if config.CPUs == 0 {
		config.CPUs = qemu.DefaultCPUs(config.Arch)
	}
	id := make([]byte, 4)
	rand.Read(id)
	serial := "qemu-" + hex.EncodeToString(id)
	err := targets.Change(l.targetsFile, func(list targets.List) error {
		if l.name == "" {
			l.name = "qemu-" + config.Arch
		}
		if _, taken := list[l.name]; taken {
			return fmt.Errorf("target %s exists already, choose another name with --target", l.name)
		}
		if config.Port == 0 {
			config.Port = list.FreePort(firstPort)
		}
		list[l.name] = targets.Target{Serial: serial, Model: "QEMU " + config.Arch, Address: "127.0.0.1", Variant: l.variant, QEMU: &config}
		return nil
	})
	if err != nil {
		return err
	}
	log.Printf("setup: added %s to %s. Use it with --target %[1]s", l.name, l.targetsFile)
	if l.imageFile == "" {
		return nil
	}
	if err := l.check(ctx); err != nil {
		return err
	}
	return l.serve(ctx, l.flash)
}

// flashQEMU replaces the disk of a simulated device.
func (l *lab) flashQEMU(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, l.flashTimeout)
	defer cancel()
	if err := l.qemu.Cut(ctx); err != nil {
		return err
	}
	if err := l.qemu.Flash(ctx, l.image.Raw); err != nil {
		return err
	}
	if err := l.startQEMU(ctx); err != nil {
		return err
	}
	l.forgetFingerprint(ctx)
	found, err := discover.Read(ctx, l.device)
	if err == nil {
		err = targets.Change(l.targetsFile, func(list targets.List) error {
			if name := list.BySerial(l.serial); name != "" {
				t := list[name]
				t.Info = found.Info
				list[name] = t
			}
			return nil
		})
	}
	if err != nil {
		log.Printf("flash: can't save the details of the device: %v", err)
	}
	return nil
}

// startQEMU switches the device on, if it is off, and waits for its system.
func (l *lab) startQEMU(ctx context.Context) error {
	if l.device == nil {
		l.device = l.newDevice()
	}
	if !l.qemu.Running() {
		if err := l.switchOn(ctx); err != nil {
			return err
		}
	}
	state, err := l.device.WaitForBoot(ctx, "", 2*time.Second)
	if err != nil {
		return fmt.Errorf("%w (see %s)", err, l.qemu.Console())
	}
	log.Printf("qemu: %s runs from slot %s, log in with: %s", l.name, state.Slot, l.login())
	return nil
}

func (l *lab) switchOn(ctx context.Context) error {
	keys, err := publicKeys(ctx)
	if err != nil {
		return err
	}
	log.Printf("qemu: starting %s, its console goes to %s", l.name, l.qemu.Console())
	return l.qemu.Start(ctx, keys)
}

func (l *lab) login() string {
	return fmt.Sprintf("ssh -p %d %s", l.qemu.Port, l.target)
}

// publicKeys returns the SSH keys of the user, which the simulated devices accept.
func publicKeys(ctx context.Context) (string, error) {
	var keys []string
	// Fails without an agent or without keys in it
	if out, err := exec.CommandContext(ctx, "ssh-add", "-L").Output(); err == nil {
		keys = append(keys, strings.TrimSpace(string(out)))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	files, _ := filepath.Glob(filepath.Join(home, ".ssh", "id_*.pub"))
	for _, file := range files {
		key, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		keys = append(keys, strings.TrimSpace(string(key)))
	}
	if len(keys) == 0 {
		return "", errors.New("you have no SSH key for logging in to the device, create one with \"ssh-keygen -t ed25519\"")
	}
	return strings.Join(keys, "\n") + "\n", nil
}

// switchQEMU runs the commands start and stop.
func switchQEMU(ctx context.Context, file, name string, on bool) error {
	l := &lab{targetsFile: file, name: name}
	list, err := targets.Load(file)
	if err != nil {
		return err
	}
	if l.name, err = list.Choose(name); err != nil {
		return err
	}
	t := list[l.name]
	if l.qemu = machine(t); l.qemu == nil {
		return fmt.Errorf("%s is a real device, only simulated ones can be started and stopped", l.name)
	}
	l.serial, l.target = t.Serial, t.Login()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if on {
		return l.startQEMU(ctx)
	}
	return l.qemu.Stop(ctx)
}

// withPort makes ssh use another port than 22.
func withPort(d *device.Device, port int) {
	d.SSH = append(d.SSH, "-p", strconv.Itoa(port))
}

// addFaults lets the test control the power and the disk of a simulated device.
func (l *lab) addFaults(t *abtest.Test, bundle string) {
	t.HoldDownload = func() (<-chan error, error) {
		info, err := os.Stat(bundle)
		if err != nil {
			return nil, err
		}
		return l.server.HoldBundles(info.Size() / 2), nil
	}
	t.CutPower = func(ctx context.Context) error {
		if err := l.qemu.Cut(ctx); err != nil {
			return err
		}
		return l.startQEMU(ctx)
	}
	t.WipeAtRestart = func(ctx context.Context, offset, length int64) error {
		if err := l.qemu.StopAtRestart(ctx); err != nil {
			return err
		}
		if err := l.qemu.Wipe(ctx, offset, length); err != nil {
			return err
		}
		return l.switchOn(ctx)
	}
}
