package main

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/thin-edge/tedge-testbench/internal/qemu"
	"github.com/thin-edge/tedge-testbench/internal/targets"
)

func TestSimulatedDevicesShareNoPort(t *testing.T) {
	list := targets.List{"a": {QEMU: &qemu.Config{Port: 2201}}, "b": {QEMU: &qemu.Config{Port: 2203}}, "pi": {}}
	if got := list.FreePort(2201); got != 2202 {
		t.Errorf("port = %d, want 2202", got)
	}
}

func TestSimulatedDeviceIsReachedThroughItsPort(t *testing.T) {
	l := &lab{serial: "s1", target: "root@127.0.0.1", qemu: &qemu.Machine{Config: qemu.Config{Port: 2205}}}
	d := l.newDevice()
	i := slices.Index(d.SSH, "-p")
	if i < 0 || d.SSH[i+1] != "2205" || d.Expected != "s1" || d.Locate != nil {
		t.Errorf("device = %+v", d)
	}
}

func TestRealDevicesAreNotStartedOrStopped(t *testing.T) {
	file := filepath.Join(t.TempDir(), "targets.yaml")
	err := targets.Change(file, func(list targets.List) error { list["pi"] = targets.Target{Serial: "1"}; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := switchQEMU(context.Background(), file, "pi", false); err == nil {
		t.Error("no error")
	}
}
