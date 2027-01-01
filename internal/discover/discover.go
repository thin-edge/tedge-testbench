// Package discover finds devices in the local network.
package discover

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
	"github.com/thin-edge/tedge-testbench/internal/qemu"
	"github.com/thin-edge/tedge-testbench/internal/targets"
)

// Found is a device that accepted the login.
type Found struct {
	Address string
	Model   string
	Serial  string
	// Name is the host name.
	Name string
	Info targets.Info
	// Host is where the bootloader looks for the rescue system, if the device can tell.
	Host string
	// wired is the address of the network cable.
	wired string
}

// Scanner searches networks. It can be used several times.
type Scanner struct {
	Networks []netip.Prefix
	User     string
	// Answers and Login are replaced by tests.
	Answers func(ctx context.Context, address string) bool
	Login   func(ctx context.Context, address string) (Found, error)

	mu      sync.Mutex
	refused map[netip.Addr]int
}

// New returns a scanner for the networks. Without any, it takes those of this computer.
func New(user string, networks ...netip.Prefix) (*Scanner, error) {
	if len(networks) == 0 {
		var err error
		if networks, err = localNetworks(); err != nil {
			return nil, err
		}
	}
	s := &Scanner{Networks: networks, User: user, Answers: answers}
	s.Login = func(ctx context.Context, address string) (Found, error) { return Login(ctx, s.User, address) }
	return s, nil
}

// maxRefused limits the logins per address, because some computers block an address that fails often.
const maxRefused = 2

// maxBits limits a search to 1024 addresses.
const maxBits = 22

// Result of a search.
type Result struct {
	Devices []Found
	// Refused lists other computers with SSH, by address.
	Refused map[string]error
}

// Scan asks every address that answers on the SSH port. If serial is not empty, it stops as soon as
// that device is found.
func (s *Scanner) Scan(ctx context.Context, serial string) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	parent := ctx
	own, err := ownAddresses()
	if err != nil {
		return Result{}, err
	}
	var addresses []netip.Addr
	for _, network := range s.Networks {
		if !network.Addr().Is4() || network.Bits() < maxBits {
			return Result{}, fmt.Errorf("%s is too large, use an IPv4 network of /%d or smaller", network, maxBits)
		}
		for a := network.Masked().Addr(); network.Contains(a); a = a.Next() {
			if !slices.Contains(own, a) && !slices.Contains(addresses, a) {
				addresses = append(addresses, a)
			}
		}
	}

	var mu sync.Mutex
	result := Result{Refused: map[string]error{}}
	each(addresses, 64, func(a netip.Addr) {
		if s.timesRefused(a) >= maxRefused || !s.Answers(ctx, a.String()) {
			return
		}
		found, err := s.Login(ctx, a.String())
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			found.Address = a.String()
		}
		match := err == nil && serial != "" && strings.EqualFold(found.Serial, serial)
		if match && s.reachesCable(ctx, found) {
			found.Address = found.wired
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			s.countRefused(a)
			result.Refused[a.String()] = err
			return
		}
		result.Devices = append(result.Devices, found)
		if match {
			cancel()
		}
	})
	result.Devices = onePerSerial(result.Devices)
	if serial != "" && slices.ContainsFunc(result.Devices, func(f Found) bool { return strings.EqualFold(f.Serial, serial) }) {
		return result, nil
	}
	return result, parent.Err()
}

// reachesCable tells if a device that answered on Wi-Fi can be used over its cable instead.
func (s *Scanner) reachesCable(ctx context.Context, f Found) bool {
	wired, err := netip.ParseAddr(f.wired)
	return err == nil && f.wired != f.Address &&
		slices.ContainsFunc(s.Networks, func(n netip.Prefix) bool { return n.Contains(wired) }) && s.Answers(ctx, f.wired)
}

func (s *Scanner) timesRefused(a netip.Addr) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[a]
}

func (s *Scanner) countRefused(a netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused == nil {
		s.refused = map[netip.Addr]int{}
	}
	s.refused[a]++
}

func answers(ctx context.Context, address string) bool {
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(address, "22"))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// each runs work for all items, with a limit for how many run at the same time.
func each[T any](items []T, limit int, work func(T)) {
	var wait sync.WaitGroup
	slots := make(chan struct{}, limit)
	for _, item := range items {
		slots <- struct{}{}
		wait.Add(1)
		go func() {
			defer func() { <-slots; wait.Done() }()
			work(item)
		}()
	}
	wait.Wait()
}

// onePerSerial keeps one address of a device with cable and Wi-Fi. The cable is better, because the
// rescue system needs it.
func onePerSerial(all []Found) []Found {
	slices.SortFunc(all, func(a, b Found) int {
		x, _ := netip.ParseAddr(a.Address)
		y, _ := netip.ParseAddr(b.Address)
		return x.Compare(y)
	})
	var kept []Found
	for _, f := range all {
		i := slices.IndexFunc(kept, func(k Found) bool { return strings.EqualFold(k.Serial, f.Serial) })
		if i < 0 {
			kept = append(kept, f)
		} else if f.Address == f.wired {
			kept[i] = f
		}
	}
	return kept
}

// script only reads, and prints lines of KEY=VALUE. The settings of the bootloader are in memory, which
// needs no tools. Not every kernel shows them, so the tools of Raspberry Pi OS are asked too. Other
// boards have neither.
const script = `PATH=$PATH:/usr/sbin:/sbin
if cd /proc/device-tree 2>/dev/null && [ -s serial-number ]; then
    echo "serial=$(tr -d '\0' <serial-number)"
    echo "model=$(tr -d '\0' <model)"
elif [ "$(cat /sys/class/dmi/id/sys_vendor 2>/dev/null)" = "` + qemu.Vendor + `" ]; then
    echo "serial=$(cat /sys/class/dmi/id/product_serial)"
    echo "model=$(cat /sys/class/dmi/id/product_name)"
else
    echo "no board with a serial number in its device tree" >&2
    exit 1
fi
has() { command -v "$1" >/dev/null; }
echo "name=$(cat /proc/sys/kernel/hostname)"
echo "memory=$(awk '$1 == "MemTotal:" { print $2 }' /proc/meminfo)"
echo "storage=$(cat /sys/block/mmcblk0/size 2>/dev/null || cat /sys/block/vda/size 2>/dev/null)"
echo "os=$(sed -n 's/^PRETTY_NAME=//p' /etc/os-release 2>/dev/null | tr -d '"')"
echo "arch=$(uname -m)"
for i in wlan0 end0 eth0; do
    [ ! -e /sys/class/net/$i/address ] || echo "mac=$(cat /sys/class/net/$i/address)"
done
echo "wired=$(ip -4 -o addr show scope global 2>/dev/null | awk '$2 ~ /^(eth|end)/ { sub("/.*", "", $4); print $4; exit }')"

if has rugix-ctrl; then echo updater=Rugix
elif has rauc; then echo updater=RAUC
elif has mender-update || has mender; then echo updater=Mender
elif has swupdate; then echo updater=SWUpdate
fi
if has tedge; then echo "agent=thin-edge.io $(tedge --version 2>/dev/null </dev/null | awk '{ print $NF; exit }')"
elif has tiny-edge; then echo "agent=$(tiny-edge --check 2>/dev/null </dev/null | awk '{ print $1, $2; exit }')"
fi

host() { tr -d '\0\r' | sed -n 's/^TFTP_IP=//p' | tail -n 1; }
found=
if [ -s aliases/blconfig ]; then
    node=$(readlink -f "./$(tr -d '\0' <aliases/blconfig)")
    for d in /sys/bus/nvmem/devices/*; do
        [ "$(readlink -f "$d/of_node")" != "$node" ] || found=$(host <"$d/nvmem")
    done
fi
[ -n "$found" ] || found=$(vcgencmd bootloader_config 2>/dev/null </dev/null | host)
[ -n "$found" ] || found=$(rpi-eeprom-config 2>/dev/null </dev/null | host)
echo "host=$found"
`

var (
	validSerial = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)
	validName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
)

// Login reads what a device tells about itself.
func Login(ctx context.Context, user, address string) (Found, error) {
	return Read(ctx, device.New(user+"@"+address))
}

// Read is like Login, for a device that is known already.
func Read(ctx context.Context, d *device.Device) (Found, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := d.Run(ctx, script)
	if err != nil {
		return Found{}, err
	}
	return parse(out)
}

// parse does not trust the answer, because any computer in the network can give one.
func parse(out string) (Found, error) {
	values := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(line, "=")
		value = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < ' ' || r > '~' {
				return -1
			}
			return r
		}, value))
		values[key] = value[:min(len(value), 100)]
	}
	f := Found{Serial: values["serial"], Model: values["model"], wired: values["wired"], Info: targets.Info{
		Memory: memory(values["memory"]), Storage: storage(values["storage"]), OS: values["os"], Arch: values["arch"],
		MAC: values["mac"], Updater: values["updater"], Agent: values["agent"],
	}}
	if !validSerial.MatchString(f.Serial) {
		return Found{}, errors.New("the device has no usable serial number")
	}
	if name, _, _ := strings.Cut(values["name"], "."); validName.MatchString(name) {
		f.Name = strings.ToLower(name)
	}
	if host, err := netip.ParseAddr(values["host"]); err == nil {
		f.Host = host.String()
	}
	return f, nil
}

// memory rounds up to the size that the board is sold with, because the system reserves a part.
func memory(kib string) string {
	n, err := strconv.Atoi(kib)
	if err != nil || n <= 0 {
		return ""
	}
	if n <= 768<<10 {
		return fmt.Sprintf("%d MB", (n+(256<<10)-1)/(256<<10)*256)
	}
	return fmt.Sprintf("%d GB", (n+(1<<20)-1)/(1<<20))
}

// storage converts sectors. The sizes on SD cards are decimal.
func storage(sectors string) string {
	n, err := strconv.ParseInt(sectors, 10, 64)
	if err != nil || n <= 0 {
		return ""
	}
	return fmt.Sprintf("%.0f GB", float64(n)*512/1e9)
}

func ownAddresses() ([]netip.Addr, error) {
	all, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var own []netip.Addr
	for _, a := range all {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			own = append(own, p.Addr())
		}
	}
	return own, nil
}

// virtual networks hold containers and virtual machines, not test devices.
var virtual = regexp.MustCompile(`^(docker|br-|veth|virbr|bridge|vmnet|utun|tun|tap|wg)`)

func localNetworks() ([]netip.Prefix, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var networks []netip.Prefix
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 || virtual.MatchString(i.Name) {
			continue
		}
		addresses, err := i.Addrs()
		if err != nil {
			return nil, err
		}
		for _, a := range addresses {
			if p, ok := searchable(a.String()); ok && !slices.Contains(networks, p) {
				networks = append(networks, p)
			}
		}
	}
	if len(networks) == 0 {
		return nil, errors.New("this computer has no private IPv4 network, set --network")
	}
	return networks, nil
}

// searchable returns the network of an address, or only the nearest 256 addresses of a large one.
func searchable(address string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(address)
	if err != nil || !p.Addr().Is4() || !p.Addr().IsPrivate() {
		return netip.Prefix{}, false
	}
	if p.Bits() < maxBits {
		p = netip.PrefixFrom(p.Addr(), 24)
	}
	return p.Masked(), true
}
