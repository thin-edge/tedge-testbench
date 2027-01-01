package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thin-edge/tedge-testbench/internal/discover"
	"github.com/thin-edge/tedge-testbench/internal/targets"
)

// network makes ssh answer with serial "abc" at one address only.
func network(t *testing.T, address string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \" $* \" in *\"@" + address + " \"*) echo abc ;; *) exit 255 ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func testLab(t *testing.T, address, host string, found ...discover.Found) *lab {
	t.Helper()
	l := &lab{targetsFile: filepath.Join(t.TempDir(), "targets.yaml")}
	err := targets.Change(l.targetsFile, func(list targets.List) error {
		list["rpi4"] = targets.Target{Serial: "abc", Address: address, Host: host, Variant: "v"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	l.scanner = &discover.Scanner{User: "root", Networks: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		Answers: func(_ context.Context, address string) bool { return len(found) > 0 && address == "192.0.2.7" },
		Login:   func(context.Context, string) (discover.Found, error) { return found[0], nil }}
	return l
}

func TestUsesTheTargetFromTheList(t *testing.T) {
	network(t, "127.0.0.1")
	l := testLab(t, "127.0.0.1", "127.0.0.1")
	if err := l.useTarget(context.Background()); err != nil || l.serial != "abc" || l.target != "root@127.0.0.1" || l.hostIP != "127.0.0.1" || l.variant != "v" {
		t.Errorf("lab = %+v, %v", l, err)
	}
}

func TestReportsThatTheComputerHasANewAddress(t *testing.T) {
	network(t, "127.0.0.1")
	if err := testLab(t, "127.0.0.1", "192.0.2.1").useTarget(context.Background()); err == nil || !strings.Contains(err.Error(), "192.0.2.1") {
		t.Errorf("err = %v", err)
	}
}

func TestFindsAndSavesTheNewAddress(t *testing.T) {
	network(t, "nowhere")
	l := testLab(t, "127.0.0.1", "", discover.Found{Serial: "ABC"})
	l.name = "rpi4"
	if err := l.useTarget(context.Background()); err != nil || l.target != "root@192.0.2.7" {
		t.Errorf("target = %s, %v", l.target, err)
	}
	list, err := targets.Load(l.targetsFile)
	if err != nil || list["rpi4"].Address != "192.0.2.7" {
		t.Errorf("saved %+v, %v", list, err)
	}
}

func TestNeedsTheDeviceUnlessItIsSwitchedOnByHand(t *testing.T) {
	network(t, "nowhere")
	for _, byHand := range []bool{false, true} {
		l := testLab(t, "127.0.0.1", "", discover.Found{Serial: "other"})
		l.name, l.noReboot = "rpi4", byHand
		if err := l.useTarget(context.Background()); (err == nil) != byHand {
			t.Errorf("by hand %v: err = %v", byHand, err)
		}
	}
}

func TestDiscoverKeepsNamesAndSettings(t *testing.T) {
	list := targets.List{"mine": {Serial: "ABC", Address: "192.0.2.1", Host: "192.0.2.9", Variant: "v"}}
	merge(list, "root", []discover.Found{
		{Serial: "abc", Address: "192.0.2.2", Model: "Raspberry Pi 4 Model B"},
		{Serial: "1234", Address: "192.0.2.3", Model: "Raspberry Pi 5 Model B", Host: "192.0.2.9"},
	})
	if m := list["mine"]; len(list) != 2 || m.Address != "192.0.2.2" || m.Host != "192.0.2.9" || m.Variant != "v" {
		t.Errorf("list = %+v", list)
	}
	if n := list["raspberry-pi-5-model-b-1234"]; n.Address != "192.0.2.3" || n.Host != "192.0.2.9" {
		t.Errorf("list = %+v", list)
	}
}

func TestRemembersThatTheNetworkStartWorks(t *testing.T) {
	l := testLab(t, "192.0.2.1", "")
	l.serial, l.hostIP = "ABC", "192.0.2.9"
	if err := l.rememberHost(); err != nil {
		t.Fatal(err)
	}
	if list, err := targets.Load(l.targetsFile); err != nil || list["rpi4"].Host != "192.0.2.9" {
		t.Errorf("list = %+v, %v", list, err)
	}
}
