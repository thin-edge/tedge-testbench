// Package targets keeps the list of devices that can be tested.
package targets

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/thin-edge/tedge-testbench/internal/qemu"
)

// Target is one device. The serial number identifies it, its address may change.
type Target struct {
	Model   string `yaml:"model,omitempty"`
	Serial  string `yaml:"serial"`
	Address string `yaml:"address"`
	// User is for SSH. Empty means root.
	User string `yaml:"user,omitempty"`
	// Host is the address at which the bootloader looks for the rescue system. It is empty if the
	// device is not set up, or if its system can't tell.
	Host string `yaml:"host,omitempty"`
	// Variant is the default for --variant.
	Variant string `yaml:"variant,omitempty"`
	// QEMU is set for simulated devices.
	QEMU *qemu.Config `yaml:"qemu,omitempty"`
	// Info is replaced by every discover.
	Info Info `yaml:"info,omitempty"`
}

// Info describes a device as it was seen last. It is only shown to the user.
type Info struct {
	Memory  string `yaml:"memory,omitempty"`
	Storage string `yaml:"storage,omitempty"`
	OS      string `yaml:"os,omitempty"`
	Arch    string `yaml:"arch,omitempty"`
	MAC     string `yaml:"mac,omitempty"`
	Updater string `yaml:"updater,omitempty"`
	Agent   string `yaml:"agent,omitempty"`
}

// Login returns USER@ADDRESS.
func (t Target) Login() string {
	if t.User == "" {
		return "root@" + t.Address
	}
	return t.User + "@" + t.Address
}

// SetLogin is the opposite of Login.
func (t *Target) SetLogin(login string) {
	at := strings.LastIndex(login, "@")
	t.Address, t.User = login[at+1:], ""
	if at > 0 && login[:at] != "root" {
		t.User = login[:at]
	}
}

// List holds the devices by name.
type List map[string]Target

type file struct {
	Targets List `yaml:"targets"`
}

// Load reads a list. A missing file is an empty list.
func Load(name string) (List, error) {
	data, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return List{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	seen := map[string]string{}
	for _, name := range f.Targets.Names() {
		serial := strings.ToLower(f.Targets[name].Serial)
		if serial == "" {
			return nil, fmt.Errorf("target %s has no serial number", name)
		}
		if other := seen[serial]; other != "" {
			return nil, fmt.Errorf("targets %s and %s have the same serial number", other, name)
		}
		seen[serial] = name
	}
	if f.Targets == nil {
		f.Targets = List{}
	}
	return f.Targets, nil
}

// Change reads the list, changes it and writes it back.
func Change(name string, change func(List) error) error {
	list, err := Load(name)
	if err != nil {
		return err
	}
	if err := change(list); err != nil {
		return err
	}
	data, err := yaml.Marshal(file{list})
	if err != nil {
		return err
	}
	data = append([]byte("# Devices of testbench. You can edit this file, but comments are lost.\n"), data...)
	// Replaced in one step, so that an interrupted write loses nothing.
	if err := os.WriteFile(name+".new", data, 0o644); err != nil {
		return err
	}
	return os.Rename(name+".new", name)
}

// Names lists the names in order.
func (l List) Names() []string {
	return slices.Sorted(maps.Keys(l))
}

// BySerial returns the name of a device, or an empty text.
func (l List) BySerial(serial string) string {
	for name, t := range l {
		if strings.EqualFold(t.Serial, serial) {
			return name
		}
	}
	return ""
}

// FreePort returns the first port from the given one that no simulated device uses.
func (l List) FreePort(port int) int {
	for slices.ContainsFunc(l.Names(), func(name string) bool { q := l[name].QEMU; return q != nil && q.Port == port }) {
		port++
	}
	return port
}

// Choose returns the name to use. Without one, it takes the only device that is set up. Others are
// never taken by default, because discover may have found them by chance.
func (l List) Choose(name string) (string, error) {
	if name != "" {
		if _, ok := l[name]; !ok {
			return "", fmt.Errorf("unknown target %q, known are: %s", name, strings.Join(l.Names(), ", "))
		}
		return name, nil
	}
	var ready []string
	for _, n := range l.Names() {
		if l[n].Host != "" || l[n].QEMU != nil {
			ready = append(ready, n)
		}
	}
	switch len(ready) {
	case 0:
		return "", errors.New("no target is set up: run \"testbench setup\" first, or choose a device with --target, or with --serial and --device")
	case 1:
		return ready[0], nil
	}
	return "", fmt.Errorf("choose one with --target: %s", strings.Join(ready, ", "))
}

var (
	revision = regexp.MustCompile(` Rev [\d.]+$`)
	notName  = regexp.MustCompile(`[^a-z0-9]+`)
)

var (
	// defaultName matches host names that say nothing about the device. Yocto uses the name of the
	// build target, such as raspberrypi-armv8.
	defaultName = regexp.MustCompile(`^(localhost|raspberrypi.*|)$`)
	// pi finds the short name of a model. Only the first generation has no number in its name.
	pi      = regexp.MustCompile(`^Raspberry Pi (Compute Module )?(\d\w*|Zero 2|Zero|Model)`)
	fullMAC = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
)

// NewName returns the host name. If that is a default, it makes up the name that the images of
// thin-edge.io would use, for example rpi4-dca632000001, or else one from the model and the end of
// the serial number. The latter is also added if another device has the host name.
func (l List) NewName(hostname, model, mac, serial string) string {
	prefix := hostname
	if defaultName.MatchString(hostname) {
		prefix = notName.ReplaceAllString(strings.ToLower(ShortModel(model)), "-")
		mac = strings.ToLower(mac)
		if m := pi.FindStringSubmatch(model); m != nil && fullMAC.MatchString(mac) {
			hostname = "rpi" + strings.ToLower(strings.ReplaceAll(strings.Replace(m[2], "Model", "1", 1), " ", "")) + "-" + strings.ReplaceAll(mac, ":", "")
			if m[1] != "" {
				hostname = "cm" + strings.TrimPrefix(hostname, "rpi")
			}
		} else {
			hostname = ""
		}
	}
	if _, taken := l[hostname]; hostname != "" && !taken {
		return hostname
	}
	if prefix = strings.Trim(prefix, "-"); prefix == "" {
		prefix = "device"
	}
	serial = strings.ToLower(serial)
	name := prefix + "-" + serial[max(0, len(serial)-4):]
	if _, taken := l[name]; taken {
		name = prefix + "-" + serial
	}
	return name
}

// ShortModel leaves the revision out.
func ShortModel(model string) string { return revision.ReplaceAllString(model, "") }
