package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUsesTheDeviceFromSetup(t *testing.T) {
	file := filepath.Join(t.TempDir(), "device.json")
	l := &lab{deviceFile: file}
	if err := l.useSaved(); err == nil || !strings.Contains(err.Error(), "testbench setup") {
		t.Errorf("without a file: err = %v", err)
	}
	s := saved{Serial: "abc", Device: "root@127.0.0.1", HostIP: "127.0.0.1"}
	if err := s.write(file); err != nil {
		t.Fatal(err)
	}
	if err := l.useSaved(); err != nil || l.serial != "abc" || l.target != "root@127.0.0.1" || l.hostIP != "127.0.0.1" {
		t.Errorf("lab = %+v, %v", l, err)
	}
}

func TestReportsThatTheComputerHasANewAddress(t *testing.T) {
	file := filepath.Join(t.TempDir(), "device.json")
	if err := (saved{Serial: "abc", Device: "root@127.0.0.1", HostIP: "192.0.2.1"}).write(file); err != nil {
		t.Fatal(err)
	}
	if err := (&lab{deviceFile: file}).useSaved(); err == nil || !strings.Contains(err.Error(), "192.0.2.1") {
		t.Errorf("err = %v", err)
	}
}
