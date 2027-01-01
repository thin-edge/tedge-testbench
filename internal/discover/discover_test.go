package discover

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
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
	got, err := parse("100000001234abcd\nRaspberry Pi 4 \x1b[1mModel B\n192.0.2.5\n192.0.2.1\n.")
	want := Found{Serial: "100000001234abcd", Model: "Raspberry Pi 4 [1mModel B", wired: "192.0.2.5", Host: "192.0.2.1"}
	if err != nil || got != want {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, bad := range []string{"", "\nmodel\n\n\n.", "a b\nmodel\n\n\n."} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
