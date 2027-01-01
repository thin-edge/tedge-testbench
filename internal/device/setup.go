package device

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// NewInteractive is like New, but ssh may ask for a password. Raspberry Pi OS often has no key yet.
func NewInteractive(target string) *Device {
	d := New(target)
	for i, arg := range d.SSH {
		if arg == "BatchMode=yes" {
			d.SSH[i] = "BatchMode=no"
		}
	}
	return d
}

// Info describes a device before it is set up.
type Info struct {
	Model  string
	Serial string
	BootID string
	// Address is the one of the network cable, because the bootloader can't use Wi-Fi.
	Address string
	// Bootloader holds the settings that the running bootloader uses.
	Bootloader string
}

const infoScript = `set -e
tr -d '\0' </proc/device-tree/model; echo
tr -d '\0' </proc/device-tree/serial-number; echo
cat /proc/sys/kernel/random/boot_id
echo "$(ip -4 -o addr show dev eth0 scope global | awk '{ sub("/.*", "", $4); print $4; exit }')"
if command -v rpi-eeprom-config >/dev/null; then
    rpi-eeprom-config </dev/null
else
    vcgencmd bootloader_config
fi
`

var supported = regexp.MustCompile(`^Raspberry Pi (Compute Module )?[45]`)

// Supported tells if setup works for a model.
func Supported(model string) bool { return supported.MatchString(model) }

// Info reads what setup needs to know.
func (d *Device) Info(ctx context.Context) (Info, error) {
	out, err := d.Run(ctx, infoScript)
	if err != nil {
		return Info{}, err
	}
	return parseInfo(out)
}

func parseInfo(out string) (Info, error) {
	lines := strings.SplitN(out, "\n", 5)
	if len(lines) != 5 {
		return Info{}, fmt.Errorf("unexpected answer from the device: %q", out)
	}
	info := Info{Model: lines[0], Serial: lines[1], BootID: lines[2], Address: lines[3], Bootloader: lines[4]}
	if !Supported(info.Model) {
		return Info{}, fmt.Errorf("this is a %q, only Raspberry Pi 4 and 5 are supported", info.Model)
	}
	if info.Address == "" {
		return Info{}, errors.New("the device has no address on eth0, connect the network cable")
	}
	return info, nil
}

// MergeBootloader sets the network start in the bootloader settings and keeps all others. It
// reports false if nothing has to change.
func MergeBootloader(current, hostIP string) (string, bool) {
	want := []string{
		"BOOT_ORDER=0xf12", // from right to left: network, SD card, start over
		"TFTP_IP=" + hostIP,
		"BOOT_WATCHDOG_TIMEOUT=120", // resets if loading the system hangs
	}
	var kept []string
	found := map[string]bool{}
	changed := false
	section := "[all]"
	for _, line := range strings.Split(strings.TrimSpace(current), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = line
		}
		ours := false
		for _, w := range want {
			key, _, _ := strings.Cut(w, "=")
			if name, _, ok := strings.Cut(line, "="); ok && strings.TrimSpace(name) == key {
				ours = true
				if line == w && section == "[all]" {
					found[w] = true
				} else {
					changed = true
				}
			}
		}
		if !ours {
			kept = append(kept, line)
		}
	}
	if !changed && len(found) == len(want) {
		return current, false
	}
	// The settings may end in a section for one model only, so [all] goes first.
	return strings.TrimSpace(strings.Join(kept, "\n")) + "\n\n[all]\n" + strings.Join(want, "\n") + "\n", true
}

// Configure stores new bootloader settings, unless they are empty, and restarts the device. All of
// it is one login, so that a password is only needed once.
func (d *Device) Configure(ctx context.Context, serial, settings string) error {
	script := fmt.Sprintf(`set -e
if [ "$(tr -d '\0' </proc/device-tree/serial-number)" != %s ]; then
    echo "another device answers at this address now, nothing was changed" >&2
    exit 1
fi
`, Quote(serial))
	if settings != "" {
		script += fmt.Sprintf(`if ! command -v rpi-eeprom-config >/dev/null; then
    echo "rpi-eeprom-config is missing, start the device with Raspberry Pi OS for the setup" >&2
    exit 1
fi
file=$(mktemp)
printf '%%s' %s >"$file"
rpi-eeprom-config --apply "$file" </dev/null
rm "$file"
`, Quote(settings))
	}
	_, err := d.Run(ctx, script+rebootScript)
	return err
}
