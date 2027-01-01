package abtest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

// ownTime is how long the device may take to go back to the old slot by itself.
var ownTime = 5 * time.Minute

// NoKernel expects the device to go back to the old slot if the new one has nothing to start.
func (t Test) NoKernel(ctx context.Context) error { return t.broken(ctx, "boot") }

// NoSystem is like NoKernel, but the kernel of the new slot starts and finds no file system.
func (t Test) NoSystem(ctx context.Context) error { return t.broken(ctx, "system") }

// findSpare prints the start and the size of a partition of the unused slot, in sectors. The numbers of
// the partitions are fixed in Rugix's settings for GRUB.
const findSpare = `set -e
case "$(rugix-ctrl system info --json | jq -r '.boot.bootFlow + " " + .boot.activeGroup') %s" in
    "grub a boot") number=3 ;;
    "grub b boot") number=2 ;;
    "grub a system") number=5 ;;
    "grub b system") number=4 ;;
    *) echo "this scenario needs a Rugix image that starts with GRUB" >&2; exit 1 ;;
esac
if grep -q "^/dev/vda$number " /proc/mounts; then
    echo "/dev/vda$number is in use" >&2
    exit 1
fi
cat /sys/class/block/vda$number/start /sys/class/block/vda$number/size
`

// wipe is how much of a partition is erased at most. Without its beginning, no file system is found.
const wipe = 64 << 20

// broken erases a partition of the new slot after the install, just before the device starts from it.
func (t Test) broken(ctx context.Context, partition string) error {
	if t.WipeAtRestart == nil || t.CutPower == nil {
		return errors.New("the disk of this device can't be changed")
	}
	out, err := t.Device.Run(ctx, fmt.Sprintf(findSpare, partition))
	if err != nil {
		return err
	}
	var start, size int64
	if _, err := fmt.Sscan(out, &start, &size); err != nil || start <= 0 || size <= 0 {
		return fmt.Errorf("can't find the %s partition of the unused slot, got %q", partition, out)
	}
	before, id, err := t.start(ctx)
	if err != nil {
		return err
	}
	wiping, cancel := context.WithCancel(ctx)
	defer cancel()
	wiped := make(chan error, 1)
	go func() { wiped <- t.WipeAtRestart(wiping, start*512, min(size*512, wipe)) }()
	if err := t.waitUntil(ctx, id, wiped, "the restart"); err != nil {
		return err
	}
	log.Printf("test: erased the %s partition of the new slot, the device should go back to slot %s", partition, before.Slot)

	alone, cancelAlone := context.WithTimeout(ctx, ownTime)
	defer cancelAlone()
	now, err := t.Device.WaitForBoot(alone, before.BootID, t.Poll)
	hangs := err != nil
	if hangs {
		if ctx.Err() != nil {
			return err
		}
		log.Printf("test: the device did not come back within %s, switching it off and on", ownTime)
		if err := t.CutPower(ctx); err != nil {
			return fmt.Errorf("the device is broken, not even switching it off and on helps: %w", err)
		}
		if now, err = t.Device.WaitForBoot(ctx, before.BootID, t.Poll); err != nil {
			return err
		}
	}
	if now.Slot != before.Slot {
		return fmt.Errorf("the device reports the erased slot %s", now.Slot)
	}
	if hangs {
		return fmt.Errorf("the device hung in the new slot, and only went back to slot %s after it was switched off and on", now.Slot)
	}
	return t.failedThenWorks(ctx, before, id)
}

// failedThenWorks expects a broken update to end as failed, and a new one to work.
func (t Test) failedThenWorks(ctx context.Context, before device.State, id string) error {
	log.Printf("test: the device is back in slot %s, waiting for the end of the update", before.Slot)
	after, final, _, err := t.wait(ctx, before, id)
	if err != nil {
		return err
	}
	if final.Status != "failed" || after.Slot != before.Slot {
		t.showLog(ctx, id)
		return fmt.Errorf("the update should have failed in slot %s, but ended as %q in slot %s", before.Slot, final.Status, after.Slot)
	}
	log.Printf("test: trying the same update again")
	return t.Update(ctx)
}

// waitUntil waits for a step of the test, and gives up if the update ends before it.
func (t Test) waitUntil(ctx context.Context, id string, done <-chan error, what string) error {
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(t.Poll):
			if u, err := t.Device.UpdateStatus(ctx, id); err == nil && ended(u) {
				t.showLog(ctx, id)
				return fmt.Errorf("the update ended as %q before %s: %s", u.Status, what, u.Reason)
			}
		case <-ctx.Done():
			return fmt.Errorf("the device did not reach %s in time", what)
		}
	}
}
