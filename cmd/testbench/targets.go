package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
	"github.com/thin-edge/tedge-testbench/internal/discover"
	"github.com/thin-edge/tedge-testbench/internal/qemu"
	"github.com/thin-edge/tedge-testbench/internal/targets"
)

// useTarget takes the device from the list, unless the command line describes one.
func (l *lab) useTarget(ctx context.Context) error {
	if l.serial != "" && l.target != "" {
		if l.name != "" {
			return errors.New("use either --target, or --serial and --device")
		}
		return nil
	}
	if l.serial != "" || l.target != "" {
		return errors.New("--serial and --device only work together")
	}
	list, err := targets.Load(l.targetsFile)
	if err != nil {
		return err
	}
	if l.name, err = list.Choose(l.name); err != nil {
		return err
	}
	t := list[l.name]
	l.serial, l.target = t.Serial, t.Login()
	if l.variant == "" {
		l.variant = t.Variant
	}
	if l.qemu = machine(t); l.qemu != nil {
		if err := l.qemu.Check(); err != nil {
			return err
		}
		l.hostIP = qemu.HostIP
		if l.noFlash {
			return l.startQEMU(ctx)
		}
		return nil
	}
	log.Printf("target: %s, serial %s, address %s", l.name, t.Serial, t.Address)
	if t.Host == "" && !l.noFlash {
		log.Printf("target: %s may not start from the network, \"testbench setup --target %[1]s\" turns it on", l.name)
	}
	if err := l.checkAddress(ctx); err != nil {
		return err
	}
	if l.hostIP == "" && t.Host != "" {
		ip, err := localAddress(l.target)
		if err != nil {
			return fmt.Errorf("find the address of this computer: %w", err)
		}
		if ip != t.Host {
			return fmt.Errorf("the device looks for this computer at %s, but its address is %s now: run \"testbench setup --target %s\" again", t.Host, ip, l.name)
		}
		l.hostIP = ip
	}
	return nil
}

// checkAddress searches the device if it is not at the saved address.
func (l *lab) checkAddress(ctx context.Context) error {
	check, cancel := context.WithTimeout(ctx, 20*time.Second)
	serial, err := device.New(l.target).Serial(check)
	cancel()
	if err == nil && strings.EqualFold(serial, l.serial) {
		return nil
	}
	if err == nil {
		err = fmt.Errorf("another device answers there (serial %q)", serial)
	}
	log.Printf("target: not at %s: %v", device.Host(l.target), err)
	if _, searchErr := l.locate(ctx); searchErr != nil {
		if l.noReboot {
			// Someone switches it on by hand, so it may be off or broken now.
			log.Printf("target: %v, going on without it", searchErr)
			return nil
		}
		return fmt.Errorf("%w\nIf the device doesn't answer any more, use --no-reboot and switch it off and on", searchErr)
	}
	return nil
}

// locate searches the network for the serial number and remembers the new address.
func (l *lab) locate(ctx context.Context) (string, error) {
	if l.scanner == nil {
		user, _, _ := strings.Cut(l.target, "@")
		var err error
		if l.scanner, err = discover.New(user); err != nil {
			return "", err
		}
	}
	log.Printf("target: searching the network for serial %s", l.serial)
	result, err := l.scanner.Scan(ctx, l.serial)
	if err != nil {
		return "", err
	}
	for _, f := range result.Devices {
		if !strings.EqualFold(f.Serial, l.serial) {
			continue
		}
		log.Printf("target: found at %s", f.Address)
		l.target = l.scanner.User + "@" + f.Address
		if l.name != "" {
			err := targets.Change(l.targetsFile, func(list targets.List) error {
				if t, ok := list[l.name]; ok {
					t.SetLogin(l.target)
					list[l.name] = t
				}
				return nil
			})
			if err != nil {
				log.Printf("target: can't save the new address: %v", err)
			}
		}
		return l.target, nil
	}
	return "", fmt.Errorf("no device with serial %s accepts a login as %s in %s", l.serial, l.scanner.User, describe(l.scanner.Networks))
}

// rememberHost notes that the network start works with this computer. Not every system can show the
// settings of the bootloader, so discover may not know.
func (l *lab) rememberHost() error {
	return targets.Change(l.targetsFile, func(list targets.List) error {
		if name := list.BySerial(l.serial); name != "" {
			t := list[name]
			t.Host = l.hostIP
			list[name] = t
		}
		return nil
	})
}

// newDevice returns the device under test, which is followed if its address changes.
func (l *lab) newDevice() *device.Device {
	d := device.New(l.target)
	l.target = d.Target
	d.Expected = l.serial
	if l.qemu != nil {
		withPort(d, l.qemu.Port)
		return d
	}
	d.Locate = l.locate
	return d
}

func describe(networks []netip.Prefix) string {
	var all []string
	for _, n := range networks {
		all = append(all, n.String())
	}
	return strings.Join(all, ", ")
}

// runDiscover adds the devices in the network to the list and updates the known ones.
func runDiscover(ctx context.Context, file, user, network string) error {
	var networks []netip.Prefix
	if network != "" {
		n, err := netip.ParsePrefix(network)
		if err != nil {
			return fmt.Errorf("--network: %w", err)
		}
		networks = append(networks, n.Masked())
	}
	scanner, err := discover.New(user, networks...)
	if err != nil {
		return err
	}
	log.Printf("discover: trying to log in as %s everywhere in %s", user, describe(scanner.Networks))
	result, err := scanner.Scan(ctx, "")
	if err != nil {
		return err
	}
	for _, address := range slices.Sorted(maps.Keys(result.Refused)) {
		log.Printf("discover: %s is left out: %s", address, reason(result.Refused[address]))
	}
	if len(result.Devices) == 0 {
		return errors.New("found no device")
	}
	err = targets.Change(file, func(list targets.List) error {
		merge(list, user, result.Devices)
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Println()
	return showTargets(file, "")
}

// reason shortens an error of ssh to its last line.
func reason(err error) string {
	lines := strings.Split(strings.TrimSpace(err.Error()), "\n")
	return lines[len(lines)-1]
}

func merge(list targets.List, user string, devices []discover.Found) {
	for _, f := range devices {
		name := list.BySerial(f.Serial)
		if name == "" {
			name = list.NewName(f.Name, f.Model, f.Info.MAC, f.Serial)
			log.Printf("discover: %s is new", name)
		}
		t := list[name]
		if t.Address != "" && t.Address != f.Address {
			log.Printf("discover: %s moved from %s to %s", name, t.Address, f.Address)
		}
		t.Serial = f.Serial
		t.SetLogin(user + "@" + f.Address)
		if f.Model != "" {
			t.Model = f.Model
		}
		t.Info = f.Info
		if f.Host != "" {
			t.Host = f.Host
		}
		list[name] = t
	}
}

// showTargets prints the whole list, or everything about one target.
func showTargets(file, name string) error {
	list, err := targets.Load(file)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return fmt.Errorf("%s has no targets yet, run \"testbench discover\" or \"testbench setup\"", file)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if name != "" {
		if name, err = list.Choose(name); err != nil {
			return err
		}
		t := list[name]
		for _, line := range [][2]string{
			{"Name", name}, {"Model", t.Model}, {"Serial number", t.Serial}, {"Memory", t.Info.Memory},
			{"Storage", t.Info.Storage}, {"System", t.Info.OS}, {"Architecture", t.Info.Arch},
			{"Update tool", t.Info.Updater}, {"Agent", t.Info.Agent}, {"MAC address", t.Info.MAC},
			{"Login", login(t)}, {"Network start", networkStart(t)}, {"Variant", t.Variant},
		} {
			if line[1] != "" {
				fmt.Fprintf(w, "%s\t%s\n", line[0], line[1])
			}
		}
		return w.Flush()
	}
	fmt.Fprintln(w, "NAME\tMODEL\tMEMORY\tSTORAGE\tSYSTEM\tUPDATES\tLOGIN\tNETWORK START")
	for _, name := range list.Names() {
		t := list[name]
		cells := []string{name, targets.ShortModel(t.Model), t.Info.Memory, t.Info.Storage, t.Info.OS, t.Info.Updater, login(t), networkStart(t)}
		for i, cell := range cells {
			if cell == "" {
				cells[i] = "-"
			}
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	return w.Flush()
}

func login(t targets.Target) string {
	if t.QEMU != nil {
		return fmt.Sprintf("%s port %d", t.Login(), t.QEMU.Port)
	}
	return t.Login()
}

func networkStart(t targets.Target) string {
	switch {
	case t.QEMU != nil:
		return "not needed"
	case t.Host != "":
		return "from " + t.Host
	case t.Model != "" && !device.Supported(t.Model):
		return "no support yet"
	}
	return "not set up"
}
