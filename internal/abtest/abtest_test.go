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

func TestPowerCut(t *testing.T) {
	settle = 0
	old, done := step{slot: "A", status: "failed"}, step{slot: "B", status: "successful"}
	for name, tc := range map[string]struct {
		steps     []step // after the cut
		afterCut  string
		wantError string
		starts    int
	}{
		"failed, then works again":  {[]step{old, old, old, done}, "A", "", 2},
		"finished by the device":    {[]step{{slot: "A", status: "install"}, done}, "A", "", 1},
		"starts the broken slot":    {nil, "B", "only half written", 1},
		"can't be updated any more": {[]step{old}, "A", "the reason", 2},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			d := &cutDevice{fakeDevice: fakeDevice{steps: []step{{slot: "A"}}, afterReboot: "B"}, afterCut: tc.afterCut}
			held := make(chan error)
			close(held)
			err := Test{Device: d, Poll: time.Millisecond,
				HoldDownload: func() (<-chan error, error) { return held, nil },
				CutPower:     func(context.Context) error { d.cut = true; d.steps = tc.steps; return nil },
			}.PowerCut(ctx)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Errorf("err = %v, want %q", err, tc.wantError)
			}
			if d.starts != tc.starts {
				t.Errorf("%d updates were started, want %d", d.starts, tc.starts)
			}
		})
	}
}

// cutDevice starts from a certain slot after the power cut.
type cutDevice struct {
	fakeDevice
	cut      bool
	hangs    bool
	afterCut string
	starts   int
}

func (d *cutDevice) StartUpdate(context.Context, device.Update) error { d.starts++; return nil }

func (d *cutDevice) WaitForBoot(ctx context.Context, old string, poll time.Duration) (device.State, error) {
	if d.hangs {
		<-ctx.Done()
		return device.State{}, ctx.Err()
	}
	if d.cut {
		d.cut = false
		return device.State{Serial: "s", BootID: "2", Slot: d.afterCut}, nil
	}
	return d.fakeDevice.WaitForBoot(ctx, old, poll)
}

func TestPowerCutNeedsADownload(t *testing.T) {
	d := &fakeDevice{steps: []step{{slot: "A", status: "failed"}}}
	err := Test{Device: d, Poll: time.Millisecond, CutPower: func(context.Context) error { t.Error("power was cut"); return nil },
		HoldDownload: func() (<-chan error, error) { return make(chan error), nil }}.PowerCut(context.Background())
	if err == nil || !strings.Contains(err.Error(), "before half of the download") {
		t.Errorf("err = %v", err)
	}
}

func TestBrokenNewSystem(t *testing.T) {
	old, done := step{slot: "A", status: "failed"}, step{slot: "B", status: "successful"}
	for name, tc := range map[string]struct {
		steps     []step // after the restart
		hangs     bool
		wantError string
	}{
		"goes back by itself":      {[]step{old, old, old, done}, false, ""},
		"hangs":                    {[]step{old}, true, "hung in the new slot"},
		"success in the old slot":  {[]step{{slot: "A", status: "successful"}}, false, "should have failed"},
		"no second update is done": {[]step{old}, false, "the reason"},
	} {
		t.Run(name, func(t *testing.T) {
			ownTime = 20 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			d := &cutDevice{fakeDevice: fakeDevice{cloud: "100\n200000", steps: []step{{slot: "A"}}, afterReboot: "B"}, afterCut: "A"}
			err := Test{Device: d, Poll: time.Millisecond,
				CutPower: func(context.Context) error { d.hangs = false; d.cut = true; return nil },
				WipeAtRestart: func(_ context.Context, offset, length int64) error {
					if offset != 51200 || length != 64<<20 {
						t.Errorf("wiped %d bytes at %d", length, offset)
					}
					d.cut, d.hangs, d.steps = true, tc.hangs, tc.steps
					return nil
				},
			}.NoKernel(ctx)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Errorf("err = %v, want %q", err, tc.wantError)
			}
		})
	}
}
