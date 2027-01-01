package abtest

import (
	"context"
	"fmt"
	"log"
	"maps"
	"slices"

	"github.com/thin-edge/tedge-testbench/internal/device"
)

// handlerScenarios are for devices without thin-edge.io that have a firmware handler of tiny-edge:
// one script with the steps check, install, verify, commit and rollback. The scenarios run the
// steps themselves, so the device needs no cloud. Without an operation from the cloud, the agent on
// the device leaves the slots alone.
var handlerScenarios = map[string]func(handlerTest, context.Context) error{
	"update":   handlerTest.update,
	"rollback": handlerTest.rollback,
	"fallback": handlerTest.fallback,
}

// maxTrialBoots is more than the images allow for a slot that nobody confirmed.
const maxTrialBoots = 5

// Names lists all scenarios.
func Names() []string {
	all := maps.Clone(handlerScenarios)
	for name := range Scenarios {
		all[name] = nil
	}
	return slices.Sorted(maps.Keys(all))
}

// findHandler prints nothing for thin-edge.io, else the handler from the settings of tiny-edge.
const findHandler = `if ! command -v tedge >/dev/null; then
    conf=/etc/tiny-edge/tiny-edge.conf
    if [ ! -r $conf ]; then
        echo "the image has neither thin-edge.io nor tiny-edge" >&2
        exit 1
    fi
    handler=$(sed -n 's/^[[:space:]]*firmware\.handler[[:space:]]*=[[:space:]]*//p' $conf | tail -n 1)
    if [ ! -x "$handler" ]; then
        echo "firmware.handler in $conf is not set to a program" >&2
        exit 1
    fi
    echo "$handler"
fi
`

// Run runs a scenario the way that fits the software on the device.
func (t Test) Run(ctx context.Context, name string) error {
	handler, err := t.Device.Run(ctx, findHandler)
	if err != nil {
		return err
	}
	if handler == "" {
		run := Scenarios[name]
		if run == nil {
			return fmt.Errorf("scenario %q is not available for images with thin-edge.io", name)
		}
		return run(t, ctx)
	}
	log.Printf("test: no thin-edge.io on the device, using %s", handler)
	run := handlerScenarios[name]
	if run == nil {
		return fmt.Errorf("scenario %q is only available for images with thin-edge.io", name)
	}
	return run(handlerTest{t, handler}, ctx)
}

type handlerTest struct {
	Test
	handler string
}

// step runs one step. What the handler prints is part of the error.
func (t handlerTest) step(ctx context.Context, name string) error {
	log.Printf("test: handler step %s", name)
	script := fmt.Sprintf(`export TINY_EDGE_HANDLER_API=1 TINY_EDGE_FIRMWARE_NAME=testbench
export TINY_EDGE_OLD_VERSION=testbench-old TINY_EDGE_NEW_VERSION=testbench-new
[ %[1]s != install ] || export TINY_EDGE_IMAGE=%[2]s
%[3]s %[1]s </dev/null >&2
`, name, device.Quote(t.BundleURL), device.Quote(t.handler))
	if _, err := t.Device.RunLong(ctx, script); err != nil {
		return fmt.Errorf("handler step %s: %w", name, err)
	}
	return nil
}

// restart restarts the device and waits for it.
func (t handlerTest) restart(ctx context.Context, from device.State) (device.State, error) {
	if err := t.Device.Reboot(ctx); err != nil {
		return device.State{}, err
	}
	state, err := t.Device.WaitForBoot(ctx, from.BootID, t.Poll)
	if err == nil {
		log.Printf("test: device now runs from slot %s", state.Slot)
	}
	return state, err
}

// install returns when the device runs the new, unconfirmed slot.
func (t handlerTest) install(ctx context.Context) (before, trial device.State, err error) {
	if before, err = t.Device.State(ctx); err != nil {
		return
	}
	log.Printf("test: installing from slot %s, this can take some minutes", before.Slot)
	for _, name := range []string{"check", "install"} {
		if err = t.step(ctx, name); err != nil {
			return
		}
	}
	if trial, err = t.restart(ctx, before); err != nil {
		return
	}
	if trial.Slot == before.Slot {
		err = fmt.Errorf("the device still runs from slot %s after the update", before.Slot)
	}
	return
}

// update expects a confirmed slot to stay for more restarts than an unconfirmed one would get.
func (t handlerTest) update(ctx context.Context) error {
	_, state, err := t.install(ctx)
	if err != nil {
		return err
	}
	for _, name := range []string{"verify", "commit"} {
		if err := t.step(ctx, name); err != nil {
			return err
		}
	}
	slot := state.Slot
	log.Printf("test: slot %s is confirmed, restarting %d times to check that it stays", slot, maxTrialBoots)
	for range maxTrialBoots {
		if state, err = t.restart(ctx, state); err != nil {
			return err
		}
		if state.Slot != slot {
			return fmt.Errorf("the device fell back to slot %s, the update was not committed", state.Slot)
		}
	}
	return nil
}

// rollback expects the handler to bring the old slot back.
func (t handlerTest) rollback(ctx context.Context) error {
	before, trial, err := t.install(ctx)
	if err != nil {
		return err
	}
	if err := t.step(ctx, "rollback"); err != nil {
		return err
	}
	after, err := t.restart(ctx, trial)
	if err != nil {
		return err
	}
	if after.Slot != before.Slot {
		return fmt.Errorf("the device runs from slot %s after the rollback, expected %s", after.Slot, before.Slot)
	}
	return nil
}

// fallback expects the bootloader to bring the old slot back if nobody confirms the new one.
func (t handlerTest) fallback(ctx context.Context) error {
	before, state, err := t.install(ctx)
	if err != nil {
		return err
	}
	log.Printf("test: not confirming slot %s, restarting until the bootloader goes back", state.Slot)
	for range maxTrialBoots {
		if state, err = t.restart(ctx, state); err != nil {
			return err
		}
		if state.Slot == before.Slot {
			return nil
		}
	}
	return fmt.Errorf("the device still runs from slot %s after %d restarts without a confirmation", state.Slot, maxTrialBoots)
}
