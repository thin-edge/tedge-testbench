package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strings"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

// saved is what setup remembers, so that the other commands need no --serial and --device.
type saved struct {
	Serial string `json:"serial"`
	Device string `json:"device"`
	HostIP string `json:"hostIP"`
}

func (s saved) write(file string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(file, append(data, '\n'), 0o644)
}

// useSaved fills in what the command line leaves out.
func (l *lab) useSaved() error {
	if l.serial != "" && l.target != "" {
		return nil
	}
	data, err := os.ReadFile(l.deviceFile)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("run \"testbench setup\" first, or set --serial and --device")
	}
	if err != nil {
		return err
	}
	var s saved
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("read %s: %w", l.deviceFile, err)
	}
	if l.serial == "" {
		l.serial = s.Serial
	}
	if l.target == "" {
		l.target = s.Device
	}
	if l.hostIP == "" && strings.EqualFold(l.serial, s.Serial) {
		ip, err := localAddress(l.target)
		if err != nil {
			return fmt.Errorf("find the address of this computer: %w", err)
		}
		if ip != s.HostIP {
			return fmt.Errorf("the device looks for this computer at %s, but its address is %s now: run \"testbench setup\" again", s.HostIP, ip)
		}
		l.hostIP = ip
	}
	return nil
}

// setup prepares the bootloader of a new device and flashes the first image, if there is one.
func (l *lab) setup(ctx context.Context, imageUser string, yes bool) error {
	if l.target == "" {
		return errors.New("--device is required, for example --device pi@raspberrypi.local")
	}
	if l.imageFile != "" {
		if err := l.checkRescue(); err != nil {
			return err
		}
	}
	old := device.NewInteractive(l.target)
	log.Printf("setup: reading the settings of %s", old.Target)
	info, err := old.Info(ctx)
	if err != nil {
		return err
	}
	if l.serial != "" && !strings.EqualFold(l.serial, info.Serial) {
		return fmt.Errorf("%s has serial %s, not %s: nothing was changed", old.Target, info.Serial, l.serial)
	}
	l.serial = info.Serial
	if l.hostIP == "" {
		if l.hostIP, err = localAddress(info.Address); err != nil {
			return fmt.Errorf("find the address of this computer, or set --host-ip: %w", err)
		}
	}
	settings, changed := device.MergeBootloader(info.Bootloader, l.hostIP)
	if !changed {
		settings = ""
	}

	fmt.Printf("\n%s, serial %s, address %s\n", info.Model, info.Serial, info.Address)
	if changed {
		fmt.Printf("- The bootloader will try the network first and look for this computer at %s.\n", l.hostIP)
	} else {
		fmt.Printf("- The bootloader settings are already right.\n")
	}
	if l.imageFile != "" {
		fmt.Printf("- ALL DATA on %s of this device will be replaced by %s.\n", l.disk, l.imageFile)
	}
	fmt.Println()
	if (changed || l.imageFile != "") && !yes && !confirm(ctx) {
		return errors.New("stopped, nothing was changed")
	}

	s := saved{Serial: info.Serial, Device: imageUser + "@" + info.Address, HostIP: l.hostIP}
	if l.imageFile == "" {
		// The system stays, and so does its user.
		if user, _, ok := strings.Cut(old.Target, "@"); ok {
			s.Device = user + "@" + info.Address
		}
		if changed {
			if err := l.applySettings(ctx, old, info, settings); err != nil {
				return err
			}
		}
	} else {
		l.device = device.New(s.Device)
		l.target = l.device.Target
		l.oldNames = []string{device.Host(old.Target)}
		err := l.serve(ctx, func(ctx context.Context) error {
			return l.flashAfter(ctx, func(ctx context.Context) error {
				log.Printf("setup: storing the bootloader settings and restarting %s", old.Target)
				return old.Configure(ctx, info.Serial, settings)
			})
		})
		if err != nil {
			return err
		}
	}
	if err := s.write(l.deviceFile); err != nil {
		return err
	}
	log.Printf("setup: done, saved in %s. \"flash\" and \"test\" need no --serial and --device now", l.deviceFile)
	return nil
}

// applySettings also checks after the restart, because the bootloader is only updated then.
func (l *lab) applySettings(ctx context.Context, d *device.Device, before device.Info, settings string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	log.Printf("setup: storing the bootloader settings and restarting %s", d.Target)
	if err := d.Configure(ctx, before.Serial, settings); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return errors.New("setup: the device did not come back after the restart")
		case <-time.After(5 * time.Second):
		}
		info, err := d.Info(ctx)
		if err != nil || info.BootID == before.BootID {
			continue
		}
		if _, changed := device.MergeBootloader(info.Bootloader, l.hostIP); changed {
			return errors.New("setup: the bootloader did not take the new settings, start the device with Raspberry Pi OS and try again")
		}
		return nil
	}
}

func confirm(ctx context.Context) bool {
	fmt.Print("Type yes to continue: ")
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n') // No input counts as no
		answer <- line
	}()
	select {
	case line := <-answer:
		return strings.EqualFold(strings.TrimSpace(line), "yes")
	case <-ctx.Done():
		return false
	}
}
