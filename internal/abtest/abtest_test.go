package abtest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

type step struct {
	slot, status string
	away         bool
}

// fakeDevice plays back one step per State call, and stays on the last one.
type fakeDevice struct {
	steps       []step
	afterReboot string
	now         step
	cloud       string // what the device answers to every script
	scripts     []string
}

func (f *fakeDevice) Run(_ context.Context, script string) (string, error) {
	f.scripts = append(f.scripts, script)
	return f.cloud, nil
}

func (f *fakeDevice) RunLong(ctx context.Context, script string) (string, error) {
	return f.Run(ctx, script)
}

func (f *fakeDevice) State(context.Context) (device.State, error) {
	f.now = f.steps[0]
	if len(f.steps) > 1 {
		f.steps = f.steps[1:]
	}
	if f.now.away {
		return device.State{}, errors.New("connection refused")
	}
	return device.State{Serial: "s", BootID: "1", Slot: f.now.slot}, nil
}

func (f *fakeDevice) Reboot(context.Context) error { return nil }

func (f *fakeDevice) WaitForBoot(context.Context, string, time.Duration) (device.State, error) {
	return device.State{Serial: "s", BootID: "2", Slot: f.afterReboot}, nil
}

func (f *fakeDevice) StartUpdate(context.Context, device.Update) error { return nil }

func (f *fakeDevice) UpdateStatus(_ context.Context, id string) (device.Update, error) {
	return device.Update{ID: id, Status: f.now.status, Reason: "the reason"}, nil
}

func TestScenarios(t *testing.T) {
	a := step{slot: "A"}
	installing := step{slot: "A", status: "install"}
	away := step{away: true}
	verify := step{slot: "B", status: "verify"}

	tests := map[string]struct {
		run         func(Test, context.Context) error
		steps       []step
		afterReboot string
		want        string // part of the error, empty for a pass
	}{
		"good update":            {Test.Update, []step{a, installing, away, verify, {slot: "B", status: "successful"}}, "B", ""},
		"update fails":           {Test.Update, []step{a, installing, {slot: "A", status: "failed"}}, "A", "the reason"},
		"success without switch": {Test.Update, []step{a, {slot: "A", status: "successful"}}, "A", "still runs from slot A"},
		"update not committed":   {Test.Update, []step{a, verify, {slot: "B", status: "successful"}}, "A", "not committed"},
		"update hangs":           {Test.Update, []step{a, installing, away}, "", "connection refused"},
		"good rollback":          {Test.Rollback, []step{a, installing, away, verify, away, {slot: "A", status: "failed"}}, "", ""},
		"rollback missing":       {Test.Rollback, []step{a, verify, {slot: "B", status: "successful"}}, "", "should have been rolled back"},
		"rollback stuck in B":    {Test.Rollback, []step{a, verify, {slot: "B", status: "failed"}}, "", "expected A"},
		"install never switched": {Test.Rollback, []step{a, installing, {slot: "A", status: "failed"}}, "", "never ran the new slot"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			err := tc.run(Test{Device: &fakeDevice{steps: tc.steps, afterReboot: tc.afterReboot}, Poll: time.Millisecond}, ctx)
			if tc.want == "" && err != nil {
				t.Errorf("err = %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRollbackPutsTheCloudAddressBack(t *testing.T) {
	for old, want := range map[string]string{
		"":               "tedge config unset c8y.url",
		noCloud:          "tedge config unset c8y.url",
		"example.c8y.io": "tedge config set c8y.url 'example.c8y.io'",
	} {
		d := &fakeDevice{cloud: old, steps: []step{{slot: "A"}, {slot: "B"}, {slot: "A", status: "failed"}}}
		if err := (Test{Device: d, Poll: time.Millisecond}).Rollback(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := d.scripts[len(d.scripts)-1]; got != want {
			t.Errorf("old address %q: last command = %q, want %q", old, got, want)
		}
	}
}

func TestShowsTheDeviceLogOfAFailedUpdate(t *testing.T) {
	d := &fakeDevice{steps: []step{{slot: "A"}, {slot: "A", status: "failed"}}}
	if err := (Test{Device: d, Poll: time.Millisecond}).Update(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if last := d.scripts[len(d.scripts)-1]; !strings.Contains(last, "workflow-firmware_update-testbench-") {
		t.Errorf("last command = %q", last)
	}
}
