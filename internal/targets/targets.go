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
		if l[n].Host != "" {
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

// Only the first generation has no number in its name.
var pi = regexp.MustCompile(`^Raspberry Pi (Compute Module )?(\d\w*|Zero 2|Zero|Model)`)

// NewName makes up a name from the model and the end of the serial number.
func (l List) NewName(model, serial string) string {
	prefix := "device"
	if m := pi.FindStringSubmatch(model); m != nil {
		prefix = "rpi"
		if m[1] != "" {
			prefix = "cm"
		}
		if m[2] == "Model" {
			m[2] = "1"
		}
		prefix += strings.ToLower(strings.ReplaceAll(m[2], " ", ""))
	}
	serial = strings.ToLower(serial)
	name := prefix + "-" + serial[max(0, len(serial)-4):]
	if _, taken := l[name]; taken {
		name = prefix + "-" + serial
	}
	return name
}
