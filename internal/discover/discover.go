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
	"strings"
	"sync"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

// Found is a device that accepted the login.
type Found struct {
	Address string
	Model   string
	Serial  string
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
	s.Login = func(ctx context.Context, address string) (Found, error) { return login(ctx, s.User, address) }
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

// script only reads. The settings of the bootloader are in memory, which needs no tools. Not every
// kernel shows them, so the tools of Raspberry Pi OS are asked too. Other boards have neither.
const script = `cd /proc/device-tree 2>/dev/null && [ -s serial-number ] || {
    echo "no board with a serial number in its device tree" >&2
    exit 1
}
tr -d '\0' <serial-number; echo
tr -d '\0' <model; echo
echo "$(ip -4 -o addr show scope global 2>/dev/null | awk '$2 ~ /^(eth|end)/ { sub("/.*", "", $4); print $4; exit }')"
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
echo "$found"
echo .
`

var validSerial = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)

func login(ctx context.Context, user, address string) (Found, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := device.New(user+"@"+address).Run(ctx, script)
	if err != nil {
		return Found{}, err
	}
	return parse(out)
}

// parse does not trust the answer, because any computer in the network can give one.
func parse(out string) (Found, error) {
	lines := strings.Split(out, "\n")
	if len(lines) != 5 {
		return Found{}, errors.New("unexpected answer")
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < ' ' || r > '~' {
				return -1
			}
			return r
		}, lines[i]))
	}
	f := Found{Serial: lines[0], Model: lines[1], wired: lines[2]}
	if !validSerial.MatchString(f.Serial) {
		return Found{}, errors.New("the device has no usable serial number")
	}
	if host, err := netip.ParseAddr(lines[3]); err == nil {
		f.Host = host.String()
	}
	return f, nil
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
