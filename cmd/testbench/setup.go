package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
	"github.com/thin-edge/tedge-testbench/internal/discover"
	"github.com/thin-edge/tedge-testbench/internal/targets"
)

// setup prepares the bootloader of a new device and flashes the first image, if there is one.
func (l *lab) setup(ctx context.Context, imageUser string, yes bool) error {
	list, err := targets.Load(l.targetsFile)
	if err != nil {
		return err
	}
	if l.target == "" {
		if _, known := list[l.name]; !known {
			return errors.New("--device is required for a new device, for example --device pi@raspberrypi.local")
		}
		l.serial, l.target = list[l.name].Serial, list[l.name].Login()
		if err := l.checkAddress(ctx); err != nil {
			return err
		}
	}
	if l.variant == "" {
		l.variant = list[l.name].Variant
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
	known := list.BySerial(info.Serial)
	if l.name == "" {
		l.name = known
	}
	if t, ok := list[l.name]; ok && !strings.EqualFold(t.Serial, info.Serial) {
		return fmt.Errorf("target %s is the device with serial %s, but this one has %s: choose another name with --target", l.name, t.Serial, info.Serial)
	}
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

	login := imageUser + "@" + info.Address
	if l.imageFile == "" {
		// The system stays, and so does its user.
		if user, _, ok := strings.Cut(old.Target, "@"); ok {
			login = user + "@" + info.Address
		}
		if changed {
			if err := l.applySettings(ctx, old, info, settings); err != nil {
				return err
			}
		}
	} else {
		l.target = login
		l.scanner = nil // It may have searched with the old user
		l.device = l.newDevice()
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
	if l.device != nil {
		login = l.device.Target // It may have moved after the flash
	}
	// Read after the flash, because the new system has another name. Without a flash, the login may
	// need a password, and then the details stay empty.
	user, address, _ := strings.Cut(login, "@")
	found, err := discover.Login(ctx, user, address)
	if err != nil {
		log.Printf("setup: can't read the details of the device: %v", err)
	}
	err = targets.Change(l.targetsFile, func(list targets.List) error {
		if l.name == "" {
			l.name = list.NewName(found.Name, info.Model, found.Info.MAC, info.Serial)
		}
		t := list[l.name]
		if known != "" && known != l.name {
			t = list[known]
			delete(list, known)
		}
		t.Serial, t.Model, t.Host, t.Variant = info.Serial, info.Model, l.hostIP, l.variant
		t.Info = found.Info
		t.SetLogin(login)
		list[l.name] = t
		return nil
	})
	if err != nil {
		return err
	}
	log.Printf("setup: done, saved as %s in %s. Use it with --target %[1]s", l.name, l.targetsFile)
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
