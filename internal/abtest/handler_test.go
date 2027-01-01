package abtest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

// slotDevice behaves like a bootloader that counts the starts of an unconfirmed slot.
type slotDevice struct {
	fakeDevice
	slot, old  string
	trials     int // starts left for the running slot, -1 if it is confirmed
	switched   bool
	steps      []string
	failing    string
	neverFalls bool
	noCommit   bool
	boots      int
}

func (d *slotDevice) Run(context.Context, string) (string, error) { return "/handler", nil }

func (d *slotDevice) RunLong(_ context.Context, script string) (string, error) {
	fields := strings.Fields(script[strings.LastIndex(script, "'/handler'"):])
	name := fields[1]
	d.steps = append(d.steps, name)
	if name == d.failing {
		return "", errors.New("signature is wrong")
	}
	switch {
	case name == "install":
		d.switched = true
	case name == "commit" && !d.noCommit:
		d.trials = -1
	case name == "rollback":
		d.trials = 0
	}
	return "", nil
}

func (d *slotDevice) State(context.Context) (device.State, error) {
	return device.State{Slot: d.slot, BootID: string(rune('a' + d.boots))}, nil
}

func (d *slotDevice) WaitForBoot(ctx context.Context, _ string, _ time.Duration) (device.State, error) {
	d.boots++
	switch {
	case d.switched:
		d.old, d.slot, d.trials, d.switched = d.slot, "B", 2, false
	case d.trials == 0 && !d.neverFalls:
		d.slot, d.trials = d.old, -1
	case d.trials > 0:
		d.trials--
	}
	return d.State(ctx)
}

func TestHandlerScenarios(t *testing.T) {
	for name, tc := range map[string]struct {
		scenario string
		device   slotDevice
		want     string // part of the error, empty for a pass
	}{
		"good update":     {"update", slotDevice{}, ""},
		"not committed":   {"update", slotDevice{noCommit: true}, "not committed"},
		"refused bundle":  {"update", slotDevice{failing: "install"}, "signature is wrong"},
		"good rollback":   {"rollback", slotDevice{}, ""},
		"good fallback":   {"fallback", slotDevice{}, ""},
		"never goes back": {"fallback", slotDevice{neverFalls: true}, "without a confirmation"},
	} {
		t.Run(name, func(t *testing.T) {
			d := tc.device
			d.slot, d.trials = "A", -1
			err := Test{Device: &d, Poll: time.Millisecond}.Run(context.Background(), tc.scenario)
			if tc.want == "" && err != nil {
				t.Errorf("err = %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if tc.scenario == "fallback" && slices.Contains(d.steps, "rollback") {
				t.Error("the handler rolled back, not the bootloader")
			}
		})
	}
}

func TestFallbackNeedsAHandler(t *testing.T) {
	err := Test{Device: &fakeDevice{}}.Run(context.Background(), "fallback")
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("err = %v", err)
	}
}
