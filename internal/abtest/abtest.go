// Package abtest holds the A/B update scenarios.
package abtest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

// Device is what the scenarios need from the device under test.
type Device interface {
	Run(ctx context.Context, script string) (string, error)
	RunLong(ctx context.Context, script string) (string, error)
	State(ctx context.Context) (device.State, error)
	Reboot(ctx context.Context) error
	WaitForBoot(ctx context.Context, oldBootID string, poll time.Duration) (device.State, error)
	StartUpdate(ctx context.Context, u device.Update) error
	UpdateStatus(ctx context.Context, id string) (device.Update, error)
}

// Test runs one scenario, normally on a freshly flashed device.
type Test struct {
	Device    Device
	BundleURL string
	// Poll is the pause between two looks at the device.
	Poll time.Duration
	// HoldDownload stops the next download of the bundle halfway and closes the channel at that point.
	HoldDownload func() (<-chan error, error)
	// CutPower switches the device off at once and then on again. Only simulated devices have it.
	CutPower func(context.Context) error
	// WipeAtRestart waits until the device restarts, overwrites a part of its disk before it starts again,
	// and returns without waiting for the system. Only simulated devices have it.
	WipeAtRestart func(ctx context.Context, offset, length int64) error
}

// These scenarios need a simulated device.
const (
	PowerCut = "power-cut"
	NoKernel = "no-kernel"
	NoSystem = "no-system"
)

// Scenarios are for devices with thin-edge.io, which runs the update as if the cloud asked for it.
var Scenarios = map[string]func(Test, context.Context) error{
	"update":   Test.Update,
	"rollback": Test.Rollback,
	PowerCut:   Test.PowerCut,
	NoKernel:   Test.NoKernel,
	NoSystem:   Test.NoSystem,
}

// Update expects a good update to switch the slot and to stay after one more restart.
func (t Test) Update(ctx context.Context) error {
	// Left behind if a rollback test was interrupted and the card was not flashed since.
	_, err := t.Device.Run(ctx, `if [ "$(tedge config get c8y.url 2>/dev/null)" = `+noCloud+` ]; then tedge config unset c8y.url; fi`)
	if err != nil {
		return err
	}
	before, after, final, _, err := t.install(ctx)
	if err != nil {
		return err
	}
	return t.checkSuccess(ctx, before, after, final)
}

// checkSuccess expects a finished update to have switched the slot, and to stay after one more restart.
func (t Test) checkSuccess(ctx context.Context, before, after device.State, final device.Update) error {
	if final.Status != "successful" {
		t.showLog(ctx, final.ID)
		return fmt.Errorf("the update ended as %q: %s", final.Status, final.Reason)
	}
	if after.Slot == before.Slot {
		return fmt.Errorf("the update reports success, but the device still runs from slot %s", before.Slot)
	}
	log.Printf("test: slot %s is active, restarting to check that the update was committed", after.Slot)
	if err := t.Device.Reboot(ctx); err != nil {
		return err
	}
	again, err := t.Device.WaitForBoot(ctx, after.BootID, t.Poll)
	if err != nil {
		return err
	}
	if again.Slot != after.Slot {
		return fmt.Errorf("the device fell back to slot %s after a restart, the update was not committed", again.Slot)
	}
	return nil
}

// settle is how long the device gets to write what it has downloaded, before the power is cut.
var settle = 5 * time.Second

// PowerCut expects the device to survive a power cut in the middle of an install: it must start from the
// old slot, and then end the update. If that ends as failed, the same update must work when it is tried again.
func (t Test) PowerCut(ctx context.Context) error {
	if t.CutPower == nil {
		return errors.New("the power of this device can't be cut")
	}
	held, err := t.HoldDownload()
	if err != nil {
		return err
	}
	before, id, err := t.start(ctx)
	if err != nil {
		return err
	}
	if err := t.waitUntil(ctx, id, held, "half of the download"); err != nil {
		return err
	}
	time.Sleep(settle)
	log.Printf("test: half of the bundle is downloaded, cutting the power")
	if err := t.CutPower(ctx); err != nil {
		return err
	}
	now, err := t.Device.WaitForBoot(ctx, before.BootID, t.Poll)
	if err != nil {
		return err
	}
	if now.Slot != before.Slot {
		return fmt.Errorf("the device started from slot %s, which is only half written", now.Slot)
	}
	log.Printf("test: the device is back in slot %s, waiting for the end of the update", now.Slot)
	after, final, _, err := t.wait(ctx, before, id)
	if err != nil {
		return err
	}
	if final.Status == "successful" {
		log.Printf("test: the device finished the update by itself")
		return t.checkSuccess(ctx, before, after, final)
	}
	if after.Slot != before.Slot {
		return fmt.Errorf("the update failed, but the device runs from slot %s", after.Slot)
	}
	log.Printf("test: trying the same update again")
	return t.Update(ctx)
}

// noCloud is a cloud address that never exists.
const noCloud = "testbench.invalid"

// Rollback expects an update to be undone when the device can't reach its cloud afterwards. The
// cloud address does not exist, so the health check in the new slot fails.
func (t Test) Rollback(ctx context.Context) error {
	old, err := t.Device.Run(ctx, "tedge config get c8y.url 2>/dev/null || true")
	if err != nil {
		return err
	}
	if _, err := t.Device.Run(ctx, "tedge config set c8y.url "+noCloud); err != nil {
		return err
	}
	defer t.restoreCloud(ctx, old)
	before, after, final, slots, err := t.install(ctx)
	if err != nil {
		return err
	}
	if final.Status != "failed" {
		t.showLog(ctx, final.ID)
		return fmt.Errorf("the update should have been rolled back, but ended as %q", final.Status)
	}
	if after.Slot != before.Slot {
		return fmt.Errorf("the device runs from slot %s after the rollback, expected %s", after.Slot, before.Slot)
	}
	// Without this check, an update that never started would pass as a rollback.
	if len(slots) < 2 {
		t.showLog(ctx, final.ID)
		return fmt.Errorf("the device never ran the new slot, so nothing was rolled back: %s", final.Reason)
	}
	return nil
}

// restoreCloud puts the cloud address back, for tests that go on without flashing.
func (t Test) restoreCloud(ctx context.Context, old string) {
	script := "tedge config unset c8y.url"
	if old != "" && old != noCloud {
		script = "tedge config set c8y.url '" + old + "'"
	}
	if _, err := t.Device.Run(ctx, script); err != nil {
		log.Printf("test: the cloud address on the device is still %s: %v", noCloud, err)
	}
}

// showLog prints what the device wrote about an update, because the next flash can erase it.
func (t Test) showLog(ctx context.Context, id string) {
	out, err := t.Device.Run(ctx, `tail -n 80 "$(tedge config get logs.path)/agent/workflow-firmware_update-`+id+`.log"`)
	if err != nil {
		log.Printf("test: can't read the log of the update: %v", err)
		return
	}
	log.Printf("test: end of the update log on the device:\n%s", out)
}

// install runs an update to its end. slots holds every slot that was seen running meanwhile.
func (t Test) install(ctx context.Context) (before, after device.State, final device.Update, slots map[string]bool, err error) {
	before, id, err := t.start(ctx)
	if err != nil {
		return
	}
	after, final, slots, err = t.wait(ctx, before, id)
	return
}

// updates makes the ids different, also for two updates in the same second.
var updates atomic.Int32

// start begins an update and returns its id.
func (t Test) start(ctx context.Context) (before device.State, id string, err error) {
	if _, err = t.Device.Run(ctx, startAgent); err != nil {
		return
	}
	if before, err = t.Device.State(ctx); err != nil {
		return
	}
	id = fmt.Sprintf("testbench-%d-%d", time.Now().Unix(), updates.Add(1))
	log.Printf("test: starting update %s from slot %s", id, before.Slot)
	err = t.Device.StartUpdate(ctx, device.Update{ID: id, Name: "testbench", Version: "1.0.0", URL: t.BundleURL})
	return
}

func ended(u device.Update) bool { return u.Status == "successful" || u.Status == "failed" }

// wait follows an update to its end.
func (t Test) wait(ctx context.Context, before device.State, id string) (after device.State, final device.Update, slots map[string]bool, err error) {
	slots = map[string]bool{before.Slot: true}
	shown := ""
	var last error
	for {
		// The device is away while it restarts, so errors only count at the end.
		var state device.State
		if state, last = t.Device.State(ctx); last == nil {
			if !slots[state.Slot] {
				log.Printf("test: device now runs from slot %s", state.Slot)
				slots[state.Slot] = true
			}
			if final, last = t.Device.UpdateStatus(ctx, id); last == nil {
				if final.Status != shown {
					shown = final.Status
					log.Printf("test: update is %s", strings.TrimSpace(final.Status+" "+final.Reason))
				}
				if ended(final) {
					after, err = t.Device.State(ctx)
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			err = errors.Join(fmt.Errorf("the update did not finish in time, last status %q", shown), last)
			return
		case <-time.After(t.Poll):
		}
	}
}

// startAgent enables the services that the images leave off until they are set up. They must be
// enabled, not only started, because the agent finishes the update after the restart.
const startAgent = `set -e
systemctl enable --now mosquitto tedge-agent
for _ in $(seq 30); do
    if [ -n "$(tedge mqtt sub --no-topic --retained-only --count 1 --duration 2s te/device/main///cmd/firmware_update)" ]; then
        exit 0
    fi
    sleep 1
done
echo "tedge-agent does not offer firmware updates" >&2
exit 1
`
