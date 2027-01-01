package device

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// namesScript prints the host name and the addresses. Addresses of container networks are left
// out, because other computers use the same ones.
const namesScript = `cat /proc/sys/kernel/hostname
ip -4 -o addr show scope global | awk '$2 ~ /^(eth|end|wlan)/ { sub("/.*", "", $4); print $4 }'
`

// The names come from the device and end up on a command line.
var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

// Hostname returns the host name without a domain, or an empty text if it is unusable.
func (d *Device) Hostname(ctx context.Context) (string, error) {
	out, err := d.Run(ctx, "cat /proc/sys/kernel/hostname")
	name, _, _ := strings.Cut(out, ".")
	if !validName.MatchString(name) {
		name = ""
	}
	return strings.ToLower(name), err
}

// Names lists what a user may type to reach the device.
func (d *Device) Names(ctx context.Context) ([]string, error) {
	out, err := d.Run(ctx, namesScript)
	if err != nil {
		return nil, err
	}
	names := []string{Host(d.Target)}
	for i, name := range strings.Fields(out) {
		if name == "localhost" || !validName.MatchString(name) {
			continue
		}
		names = append(names, name)
		if i == 0 && !strings.Contains(name, ".") {
			names = append(names, name+".local")
		}
	}
	return names, nil
}

// Host returns an SSH target without the user.
func Host(target string) string {
	return target[strings.LastIndex(target, "@")+1:]
}

// KnownHosts returns the file in which ssh stores the fingerprints for the current user.
func KnownHosts() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".ssh", "known_hosts"), err
}

// Forget removes the entries of the names from a known_hosts file and returns the names that had
// one. ssh-keygen also finds hashed entries and keeps the old file as known_hosts.old.
func Forget(ctx context.Context, file string, names []string) ([]string, error) {
	var removed []string
	if _, err := os.Stat(file); os.IsNotExist(err) {
		return nil, nil
	}
	for _, name := range names {
		// Fails if there is no entry
		if exec.CommandContext(ctx, "ssh-keygen", "-f", file, "-F", name).Run() != nil {
			continue
		}
		if out, err := exec.CommandContext(ctx, "ssh-keygen", "-f", file, "-R", name).CombinedOutput(); err != nil {
			return removed, fmt.Errorf("remove %s from %s: %w: %s", name, file, err, strings.TrimSpace(string(out)))
		}
		removed = append(removed, name)
	}
	return removed, nil
}
