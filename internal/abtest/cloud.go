package abtest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strings"
	"time"

	"pi-ab-lab/internal/cloud"
	"pi-ab-lab/internal/device"
)

// Cloud is what the test needs from Cumulocity.
type Cloud interface {
	Host() string
	Register(ctx context.Context, id, password string) error
	Device(ctx context.Context, externalID string) (*cloud.Device, error)
	CancelOld(ctx context.Context, deviceID string) error
	Update(ctx context.Context, deviceID string, f cloud.Firmware) (cloud.Operation, error)
	Operation(ctx context.Context, id string) (cloud.Operation, error)
}

// agent is the software that connects the device to Cumulocity.
type agent struct {
	name     string
	id       string // external id of the device in the tenant
	firmware string // name that the agent expects for its firmware
	version  string // version that runs now, if the agent knows it
	restarts int    // enough to notice a slot that was not confirmed
	logs     string // script that prints the logs of an operation
}

// CloudUpdate sends the update as a user would, from Cumulocity, and leaves everything on the device
// to its agent. version must be the one in the new image, if the agent checks that.
func (t Test) CloudUpdate(ctx context.Context, c Cloud, version string) error {
	before, err := t.Device.State(ctx)
	if err != nil {
		return err
	}
	if err := t.waitForClock(ctx); err != nil {
		return err
	}
	a, err := t.connect(ctx, c, before.Serial)
	if err != nil {
		return err
	}
	if a.version != "" && a.version == version {
		return fmt.Errorf("the device already runs version %s, and %s refuses to install the same one: use a bundle with another version", version, a.name)
	}
	d, err := t.waitForSupport(ctx, c, a)
	if err != nil {
		return err
	}
	if err := c.CancelOld(ctx, d.ID); err != nil {
		return err
	}
	op, err := c.Update(ctx, d.ID, cloud.Firmware{Name: a.firmware, Version: version, URL: t.BundleURL})
	if err != nil {
		return err
	}
	log.Printf("cloud: operation %s asks %s for version %s", op.ID, a.id, version)
	after, err := t.follow(ctx, c, a, op, before)
	if err != nil {
		t.showAgentLog(ctx, a, op.ID)
		return err
	}
	if after.Slot == before.Slot {
		t.showAgentLog(ctx, a, op.ID)
		return fmt.Errorf("the operation is successful, but the device still runs from slot %s", before.Slot)
	}
	if err := t.waitForVersion(ctx, c, a, version); err != nil {
		return err
	}
	log.Printf("test: slot %s is active, checking that it stays after a restart (%d times)", after.Slot, a.restarts)
	for state := after; a.restarts > 0; a.restarts-- {
		if err := t.Device.Reboot(ctx); err != nil {
			return err
		}
		if state, err = t.Device.WaitForBoot(ctx, state.BootID, t.Poll); err != nil {
			return err
		}
		if state.Slot != after.Slot {
			return fmt.Errorf("the device fell back to slot %s after a restart, the update was not committed", state.Slot)
		}
	}
	return nil
}

// waitForClock waits for the time from the network. A Raspberry Pi may start with a time that is
// months old, and then no certificate is valid.
func (t Test) waitForClock(ctx context.Context) error {
	_, err := t.Device.Run(ctx, `command -v timedatectl >/dev/null || exit 0
i=0
until timedatectl | grep -q 'synchronized: yes'; do
    i=$((i + 1))
    if [ $i -gt 60 ]; then
        echo "the device got no time from the network, it is $(date)" >&2
        exit 1
    fi
    sleep 2
done`)
	return err
}

// connect registers the device if necessary.
func (t Test) connect(ctx context.Context, c Cloud, serial string) (agent, error) {
	settings, err := t.Device.Run(ctx, `if command -v tedge >/dev/null; then echo thin-edge
elif command -v tiny-edge >/dev/null; then tiny-edge --check
else echo "the image has neither thin-edge.io nor tiny-edge" >&2; exit 1; fi`)
	if err != nil {
		return agent{}, err
	}
	if settings == "thin-edge" {
		return t.connectThinEdge(ctx, c, serial)
	}
	return t.connectTinyEdge(ctx, c, settings)
}

func (t Test) connectThinEdge(ctx context.Context, c Cloud, serial string) (agent, error) {
	a := agent{name: "thin-edge.io", id: "ab-lab-" + serial, firmware: "ab-lab", restarts: 1,
		logs: `tail -n 80 "$(tedge config get logs.path)/agent/workflow-firmware_update-c8y-mapper-%s.log"`}
	// Fails if the device is not connected, or to another tenant
	id, err := t.Device.Run(ctx, fmt.Sprintf(`set -e
[ "$(tedge config get c8y.url)" = %s ]
tedge connect c8y --test >&2
tedge config get device.id`, device.Quote(c.Host())))
	if err == nil && id != "" {
		log.Printf("cloud: the device is already connected as %s", id)
		a.id = id
		return a, nil
	}
	password := rand.Text()
	log.Printf("cloud: registering %s on %s", a.id, c.Host())
	if err := c.Register(ctx, a.id, password); err != nil {
		return a, err
	}
	_, err = t.Device.Run(ctx, fmt.Sprintf(`set -e
tedge config set c8y.url %s >&2
tedge cert download c8y --device-id %s --one-time-password %s --retry-every 5s --max-timeout 2m >&2
tedge connect c8y >&2
systemctl enable --now tedge-agent >&2`, device.Quote(c.Host()), device.Quote(a.id), device.Quote(password)))
	return a, err
}

func (t Test) connectTinyEdge(ctx context.Context, c Cloud, settings string) (agent, error) {
	get := func(key string) string {
		for _, line := range strings.Split(settings, "\n") {
			if value, ok := strings.CutPrefix(line, key+" = "); ok {
				value, _, _ = strings.Cut(value, " (") // Some lines end with a hint
				return value
			}
		}
		return ""
	}
	a := agent{name: "tiny-edge", id: get("device.id"), firmware: get("firmware.name"), version: get("firmware.version"),
		restarts: maxTrialBoots, logs: "journalctl -u tiny-edge -u rauc -n 80 --no-pager # %s"}
	stateDir := get("agent.state_dir")
	if a.id == "" || a.firmware == "" || stateDir == "" {
		return a, fmt.Errorf("can't read the settings of tiny-edge: %q", settings)
	}
	// The agent writes the address again if it still has to be registered.
	address, err := t.Device.Run(ctx, fmt.Sprintf(`set -e
host=%s
if [ -x /usr/libexec/tiny-edge-start ]; then
    echo "$host" >/data/c8y-url
elif ! tiny-edge --check | grep -qxF "c8y.url = $host"; then
    echo "the image is built for another Cumulocity host, set c8y.url to $host" >&2
    exit 1
fi
file=%s/registration-url
rm -f "$file"
systemctl restart tiny-edge
i=0
while [ ! -s "$file" ] && [ $i -lt 30 ]; do
    i=$((i + 1))
    sleep 1
done
[ ! -s "$file" ] || cat "$file"`, device.Quote(c.Host()), device.Quote(stateDir)))
	if err != nil {
		return a, err
	}
	if address == "" {
		log.Printf("cloud: tiny-edge does not ask for a registration, so %s should be registered already", a.id)
		return a, nil
	}
	id, password, err := parseRegistration(address)
	if err != nil {
		return a, err
	}
	a.id = id
	log.Printf("cloud: registering %s on %s", a.id, c.Host())
	return a, c.Register(ctx, id, password)
}

// parseRegistration reads the address that a user would open to register the device. The password is
// left out of the error.
func parseRegistration(address string) (id, password string, err error) {
	_, query, _ := strings.Cut(address, "?")
	values, err := url.ParseQuery(query)
	if err == nil {
		id, password = values.Get("externalId"), values.Get("one-time-password")
	}
	if id == "" || password == "" {
		return "", "", errors.New("the registration address of tiny-edge has no id or password")
	}
	return id, password, nil
}

// waitFor polls until ready returns true. what is used in the error if ctx ends first.
func (t Test) waitFor(ctx context.Context, limit time.Duration, what string, ready func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last error
	for {
		ok, err := ready(ctx)
		if ok {
			return nil
		}
		if ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("%s: %w", what, ctx.Err()), last)
		case <-time.After(t.Poll):
		}
	}
}

func (t Test) waitForSupport(ctx context.Context, c Cloud, a agent) (d *cloud.Device, err error) {
	log.Printf("cloud: waiting until %s offers firmware updates", a.id)
	err = t.waitFor(ctx, 5*time.Minute, a.id+" does not offer firmware updates in Cumulocity", func(ctx context.Context) (bool, error) {
		found, err := c.Device(ctx, a.id)
		if err != nil || found == nil {
			return false, err
		}
		d = found
		return slices.Contains(d.Supported, "c8y_Firmware"), nil
	})
	return d, err
}

// waitForVersion checks what a user sees in Cumulocity.
func (t Test) waitForVersion(ctx context.Context, c Cloud, a agent, version string) error {
	shown := ""
	err := t.waitFor(ctx, time.Minute, "Cumulocity does not show the new version", func(ctx context.Context) (bool, error) {
		d, err := c.Device(ctx, a.id)
		if err != nil || d == nil {
			return false, err
		}
		shown = d.Firmware.Version
		return shown == version, nil
	})
	if err != nil {
		return fmt.Errorf("%w (it shows %q, not %q)", err, shown, version)
	}
	log.Printf("cloud: Cumulocity shows version %s", version)
	return nil
}

// follow waits for the end of the operation and returns the state of the device then.
func (t Test) follow(ctx context.Context, c Cloud, a agent, op cloud.Operation, before device.State) (device.State, error) {
	status, slot := "", before.Slot
	var last error
	for {
		if state, err := t.Device.State(ctx); err == nil && state.Slot != slot {
			slot = state.Slot
			log.Printf("test: device now runs from slot %s", slot)
		}
		now, err := c.Operation(ctx, op.ID)
		if last = err; err == nil {
			if now.Status != status {
				status = now.Status
				log.Printf("cloud: operation is %s", status)
			}
			switch status {
			case "SUCCESSFUL":
				return t.Device.WaitForBoot(ctx, "", t.Poll)
			case "FAILED":
				return device.State{}, fmt.Errorf("the operation failed: %s", now.FailureReason)
			}
		}
		select {
		case <-ctx.Done():
			return device.State{}, errors.Join(fmt.Errorf("the operation did not finish in time, last status %q", status), last)
		case <-time.After(t.Poll):
		}
	}
}

func (t Test) showAgentLog(ctx context.Context, a agent, operation string) {
	// Still wanted after a timeout
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	out, err := t.Device.Run(ctx, fmt.Sprintf(a.logs, operation))
	if err != nil {
		log.Printf("test: can't read the log of %s: %v", a.name, err)
		return
	}
	log.Printf("test: end of the log of %s:\n%s", a.name, out)
}
