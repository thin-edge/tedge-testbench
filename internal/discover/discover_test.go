package discover

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/thin-edge/tedge-testbench/internal/targets"
)

// fake is a network of devices by address. Addresses without a serial number refuse the login.
type fake struct {
	devices map[string]Found
	mu      sync.Mutex
	logins  map[string]int
}

func (f *fake) scanner(network string) *Scanner {
	f.logins = map[string]int{}
	return &Scanner{Networks: []netip.Prefix{netip.MustParsePrefix(network)},
		Answers: func(_ context.Context, address string) bool { _, ok := f.devices[address]; return ok },
		Login: func(_ context.Context, address string) (Found, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.logins[address]++
			if f.devices[address].Serial == "" {
				return Found{}, errors.New("Permission denied")
			}
			return f.devices[address], nil
		}}
}

func TestListsEachDeviceOnceWithItsCable(t *testing.T) {
	f := &fake{devices: map[string]Found{
		"192.0.2.9":  {Serial: "aaa", wired: "192.0.2.20"},
		"192.0.2.20": {Serial: "AAA", wired: "192.0.2.20"},
		"192.0.2.30": {Serial: "bbb"},
		"192.0.2.40": {},
	}}
	got, err := f.scanner("192.0.2.0/24").Scan(context.Background(), "")
	if err != nil || len(got.Devices) != 2 || got.Devices[0].Address != "192.0.2.20" || got.Devices[1].Address != "192.0.2.30" {
		t.Errorf("got %+v, %v", got.Devices, err)
	}
	if len(got.Refused) != 1 || got.Refused["192.0.2.40"] == nil {
		t.Errorf("refused %v", got.Refused)
	}
}

func TestPrefersTheCableOfTheWantedDevice(t *testing.T) {
	f := &fake{devices: map[string]Found{"192.0.2.9": {Serial: "aaa", wired: "192.0.2.200"}}}
	s := f.scanner("192.0.2.0/24")
	for _, want := range []string{"192.0.2.9", "192.0.2.200"} {
		got, err := s.Scan(context.Background(), "AAA")
		if err != nil || len(got.Devices) != 1 || got.Devices[0].Address != want {
			t.Errorf("got %+v, %v, want %s", got.Devices, err, want)
		}
		f.devices["192.0.2.200"] = Found{Serial: "aaa", wired: "192.0.2.200"}
	}
}

func TestStopsLoggingInWhereItIsRefused(t *testing.T) {
	f := &fake{devices: map[string]Found{"192.0.2.9": {}}}
	s := f.scanner("192.0.2.0/24")
	for range 5 {
		if _, err := s.Scan(context.Background(), "aaa"); err != nil {
			t.Fatal(err)
		}
	}
	if f.logins["192.0.2.9"] != maxRefused {
		t.Errorf("%d logins", f.logins["192.0.2.9"])
	}
}

func TestRefusesLargeNetworks(t *testing.T) {
	if _, err := (&fake{}).scanner("10.0.0.0/8").Scan(context.Background(), ""); err == nil {
		t.Error("no error")
	}
}

func TestSearchesOnlyThePrivateNeighbourhood(t *testing.T) {
	for address, want := range map[string]string{
		"192.168.68.54/22": "192.168.68.0/22",
		"10.1.2.3/8":       "10.1.2.0/24",
		"8.8.8.8/24":       "",
		"fe80::1/64":       "",
	} {
		got, ok := searchable(address)
		if ok != (want != "") || ok && got.String() != want {
			t.Errorf("%s: got %s, %v", address, got, ok)
		}
	}
}

func TestReadsTheAnswerOfADevice(t *testing.T) {
	got, err := parse(`serial=100000001234abcd
model=Raspberry Pi 4 ` + "\x1b" + `[1mModel B
name=RPi4-dca632000001.local
memory=3882904
storage=62333952
os=Poky (Yocto Project)
wired=192.0.2.5
host=192.0.2.1`)
	want := Found{Serial: "100000001234abcd", Model: "Raspberry Pi 4 [1mModel B", Name: "rpi4-dca632000001", wired: "192.0.2.5", Host: "192.0.2.1",
		Info: targets.Info{Memory: "4 GB", Storage: "32 GB", OS: "Poky (Yocto Project)"}}
	if err != nil || got != want {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, bad := range []string{"", "model=x", "serial=a b"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if got, err := parse("serial=1\nname=$(reboot)\nmemory=x\nhost=x"); err != nil || got != (Found{Serial: "1"}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestShowsTheMemoryThatTheBoardIsSoldWith(t *testing.T) {
	for kib, want := range map[string]string{"440000": "512 MB", "185000": "256 MB", "930000": "1 GB", "3882904": "4 GB", "16600000": "16 GB"} {
		if got := memory(kib); got != want {
			t.Errorf("%s: got %s, want %s", kib, got, want)
		}
	}
}

func TestReadsTheHostFromEachSource(t *testing.T) {
	const config = "[all]\nBOOT_ORDER=0xf12\nTFTP_IP=192.0.2.1\n"
	for _, source := range []string{"memory", "vcgencmd", "rpi-eeprom-config", "none"} {
		t.Run(source, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"dt/serial-number": "abc\x00", "dt/model": "Raspberry Pi 4\x00"}
			switch source {
			case "none":
			case "memory":
				files["dt/aliases/blconfig"] = "/reserved/nvram@1\x00"
				files["dt/reserved/nvram@1/reg"] = ""
				files["nvmem/rmem0/nvmem"] = config + "\x00\x00"
			default:
				files["bin/"+source] = "#!/bin/sh\nprintf '" + config + "'\n"
			}
			for name, content := range files {
				name = filepath.Join(dir, name)
				if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(content), 0o755)); err != nil {
					t.Fatal(err)
				}
			}
			if source == "memory" {
				if err := os.Symlink(filepath.Join(dir, "dt/reserved/nvram@1"), filepath.Join(dir, "nvmem/rmem0/of_node")); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", strings.NewReplacer("/proc/device-tree", dir+"/dt", "/sys/bus/nvmem/devices", dir+"/nvmem").Replace(script))
			cmd.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"))
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			got, err := parse(strings.TrimSpace(string(out)))
			want := "192.0.2.1"
			if source == "none" {
				want = ""
			}
			if err != nil || got.Host != want || got.Serial != "abc" {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}
