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

	"github.com/thin-edge/tedge-testbench/internal/cloud"
	"github.com/thin-edge/tedge-testbench/internal/device"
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

// CloudTest sends the update as a user would, from Cumulocity, and leaves everything on the device
// to its agent.
type CloudTest struct {
	Test
	Cloud Cloud
	// Version must be the one in the new image, if the agent checks that.
	Version string
	// DamagedURL is the address of a copy of the bundle that can't be installed.
	DamagedURL string
}

// CloudNames lists the scenarios of CloudTest. update is the last one, because it leaves a version
// on the device that some agents refuse to install again.
var CloudNames = []string{"damaged", "unreachable", "update"}

// Run runs one scenario of CloudNames.
func (t CloudTest) Run(ctx context.Context, name string) error {
	// Left behind if a test was interrupted and the card was not flashed since.
	if _, err := t.Device.Run(ctx, t.repairAddress()); err != nil {
		return err
	}
	switch name {
	case "update":
		return t.update(ctx)
	case "damaged":
		return t.damaged(ctx)
	case "unreachable":
		return t.unreachable(ctx)
	}
	return fmt.Errorf("scenario %q is not available with Cumulocity", name)
}

// update expects the new version to run, to stay, and to be shown in Cumulocity.
func (t CloudTest) update(ctx context.Context) error {
	s, err := t.prepare(ctx)
	if err != nil {
		return err
	}
	end, err := t.install(ctx, s, t.BundleURL, nil)
	if err != nil {
		return err
	}
	if end.op.Status == "FAILED" {
		return t.failure(ctx, s, end, "the operation failed: %s", end.op.FailureReason)
	}
	after := end.state
	if after.Slot == s.before.Slot {
		return t.failure(ctx, s, end, "the operation is successful, but the device still runs from slot %s", s.before.Slot)
	}
	if err := t.waitForVersion(ctx, s.agent); err != nil {
		return err
	}
	log.Printf("test: slot %s is active, checking that it stays after a restart (%d times)", after.Slot, s.agent.restarts)
	for state := after; s.agent.restarts > 0; s.agent.restarts-- {
		if state, err = t.restart(ctx, state); err != nil {
			return err
		}
		if state.Slot != after.Slot {
			return fmt.Errorf("the device fell back to slot %s after a restart, the update was not committed", state.Slot)
		}
	}
	return nil
}

// damaged expects the device to refuse a bundle with errors and to stay as it is.
func (t CloudTest) damaged(ctx context.Context) error {
	s, err := t.prepare(ctx)
	if err != nil {
		return err
	}
	end, err := t.install(ctx, s, t.DamagedURL, nil)
	if err != nil {
		return err
	}
	if end.slots > 1 {
		return t.failure(ctx, s, end, "the device started the new slot, although the bundle is damaged")
	}
	return t.checkOldSystem(ctx, s, end)
}

// unreachable expects the device to go back to the old slot, because Cumulocity can't be reached
// from the new one. The wrong address is written before the update. Nothing reads it before the next
// start, which is the one from the new slot, so the old system can still do the update.
func (t CloudTest) unreachable(ctx context.Context) error {
	s, err := t.prepare(ctx)
	if err != nil {
		return err
	}
	// Also after a timeout or Ctrl-C
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, err := t.Device.Run(ctx, t.repairAddress()); err != nil {
			log.Printf("test: the device may still have the wrong address %s for Cumulocity: %v", noCloud, err)
		}
	}()
	log.Printf("test: the new slot will look for Cumulocity at %s", noCloud)
	if _, err := t.Device.Run(ctx, breakAddress); err != nil {
		return err
	}
	address, back := "", false
	end, err := t.install(ctx, s, t.BundleURL, func(ctx context.Context, now device.State) error {
		if now.Slot != s.before.Slot {
			if address == noCloud {
				return nil
			}
			found, err := t.Device.Run(ctx, readAddress)
			if err == nil {
				address = found
			}
			return err
		}
		if now.BootID == s.before.BootID {
			return nil // Not restarted yet
		}
		if !back {
			back = true
			log.Printf("test: device is back in slot %s, giving it the right address again", now.Slot)
		}
		// Repeated until the operation ends, as the agent may reconnect at the same time.
		_, err := t.Device.Run(ctx, t.repairAddress()+reconnect)
		return err
	})
	if err != nil {
		return err
	}
	// Without these checks, an update that failed for another reason would pass.
	if end.slots < 2 {
		return t.failure(ctx, s, end, "the device never ran the new slot, so nothing was rolled back: %s", end.op.FailureReason)
	}
	if address != noCloud {
		return t.failure(ctx, s, end, "the new slot used the address %q, so Cumulocity was not unreachable", address)
	}
	return t.checkOldSystem(ctx, s, end)
}

// breakAddress sets an address that does not exist, without a restart of anything. mosquitto has its
// own copy of it.
const breakAddress = `set -e
if command -v tedge >/dev/null; then
    tedge config set c8y.url ` + noCloud + ` >&2
    bridge=/etc/tedge/mosquitto-conf/c8y-bridge.conf
    if [ -f $bridge ]; then
        changed=$(sed 's/^address .*/address ` + noCloud + `:8883/' $bridge)
        printf '%s\n' "$changed" >$bridge
    fi
elif [ -x /usr/libexec/tiny-edge-start ]; then
    echo ` + noCloud + ` >/data/c8y-url
else
    echo "the image does not keep the address of Cumulocity in /data/c8y-url" >&2
    exit 1
fi
sync`

const readAddress = `if command -v tedge >/dev/null; then tedge config get c8y.url; else cat /data/c8y-url; fi`

// repairAddress undoes breakAddress. It changes nothing if the address is not the wrong one.
func (t CloudTest) repairAddress() string {
	return fmt.Sprintf(`host=%s
if command -v tedge >/dev/null; then
    if [ "$(tedge config get c8y.url 2>/dev/null)" = %[2]s ]; then
        tedge config set c8y.url "$host" >&2 || exit 1
        tedge reconnect c8y >&2 || true
    fi
elif [ "$(cat /data/c8y-url 2>/dev/null)" = %[2]s ]; then
    echo "$host" >/data/c8y-url || exit 1
    systemctl restart tiny-edge || exit 1
fi
`, device.Quote(t.Cloud.Host()), noCloud)
}

// reconnect is for thin-edge.io only, tiny-edge tries again by itself.
const reconnect = `if command -v tedge >/dev/null; then
    tedge connect c8y --test >&2 || tedge reconnect c8y >&2
fi`

// session is a connected device that is ready for an update.
type session struct {
	before device.State
	agent  agent
	id     string // in Cumulocity
	shown  string // version in Cumulocity before the update
}

func (t CloudTest) prepare(ctx context.Context) (s session, err error) {
	if s.before, err = t.Device.State(ctx); err != nil {
		return
	}
	if err = t.waitForClock(ctx); err != nil {
		return
	}
	if s.agent, err = t.connect(ctx, t.Cloud, s.before.Serial); err != nil {
		return
	}
	if s.agent.version != "" && s.agent.version == t.Version {
		err = fmt.Errorf("the device already runs version %s, and %s refuses to install the same one: use a bundle with another version", t.Version, s.agent.name)
		return
	}
	d, err := t.waitForSupport(ctx, t.Cloud, s.agent)
	if err != nil {
		return
	}
	s.id, s.shown = d.ID, d.Firmware.Version
	err = t.Cloud.CancelOld(ctx, d.ID)
	return
}

// outcome is how an operation ended.
type outcome struct {
	op    cloud.Operation
	state device.State
	slots int // number of slots that were seen running
}

// install asks for the update and follows it to its end. watch gets every state of the device.
func (t CloudTest) install(ctx context.Context, s session, address string, watch func(context.Context, device.State) error) (outcome, error) {
	op, err := t.Cloud.Update(ctx, s.id, cloud.Firmware{Name: s.agent.firmware, Version: t.Version, URL: address})
	if err != nil {
		return outcome{}, err
	}
	log.Printf("cloud: operation %s asks %s for version %s", op.ID, s.agent.id, t.Version)
	end, err := t.follow(ctx, op, s.before, watch)
	if err != nil {
		t.showAgentLog(ctx, s.agent, op.ID)
	}
	return end, err
}

// failure shows the log of the agent and returns the error.
func (t CloudTest) failure(ctx context.Context, s session, end outcome, format string, args ...any) error {
	t.showAgentLog(ctx, s.agent, end.op.ID)
	return fmt.Errorf(format, args...)
}

// checkOldSystem expects a failed operation and an unchanged device.
func (t CloudTest) checkOldSystem(ctx context.Context, s session, end outcome) error {
	if end.op.Status != "FAILED" {
		return t.failure(ctx, s, end, "the update should have failed, but the operation is %s", end.op.Status)
	}
	log.Printf("cloud: the operation failed as expected, Cumulocity shows the reason %q", end.op.FailureReason)
	if end.state.Slot != s.before.Slot {
		return t.failure(ctx, s, end, "the device runs from slot %s after the failed update, expected %s", end.state.Slot, s.before.Slot)
	}
	log.Printf("test: slot %s is active, checking that it still starts", end.state.Slot)
	state, err := t.restart(ctx, end.state)
	if err != nil {
		return err
	}
	if state.Slot != s.before.Slot {
		return fmt.Errorf("the device runs from slot %s after a restart, expected %s", state.Slot, s.before.Slot)
	}
	d, err := t.Cloud.Device(ctx, s.agent.id)
	if err != nil {
		return err
	}
	// The version can be shown before, if an earlier test installed it.
	if d != nil && d.Firmware.Version == t.Version && s.shown != t.Version {
		return fmt.Errorf("Cumulocity shows version %s, but the update failed", t.Version)
	}
	return nil
}

func (t CloudTest) restart(ctx context.Context, from device.State) (device.State, error) {
	if err := t.Device.Reboot(ctx); err != nil {
		return device.State{}, err
	}
	return t.Device.WaitForBoot(ctx, from.BootID, t.Poll)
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
	a := agent{name: "thin-edge.io", id: "testbench-" + serial, firmware: "testbench", restarts: 1,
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
func (t CloudTest) waitForVersion(ctx context.Context, a agent) error {
	shown, version := "", t.Version
	err := t.waitFor(ctx, time.Minute, "Cumulocity does not show the new version", func(ctx context.Context) (bool, error) {
		d, err := t.Cloud.Device(ctx, a.id)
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

// follow waits for the end of the operation.
func (t CloudTest) follow(ctx context.Context, op cloud.Operation, before device.State, watch func(context.Context, device.State) error) (end outcome, err error) {
	slot := before.Slot
	seen := map[string]bool{slot: true}
	end.op = op
	status := ""
	var last, lastWatch error
	for {
		// The device is away while it restarts, so its errors don't count.
		if state, err := t.Device.State(ctx); err == nil {
			if state.Slot != slot {
				slot = state.Slot
				seen[slot] = true
				log.Printf("test: device now runs from slot %s", slot)
			}
			if watch != nil {
				lastWatch = watch(ctx, state)
			}
		}
		now, err := t.Cloud.Operation(ctx, op.ID)
		if last = err; err == nil {
			if now.Status != status {
				status = now.Status
				log.Printf("cloud: operation is %s", status)
			}
			if status == "SUCCESSFUL" || status == "FAILED" {
				end.op, end.slots = now, len(seen)
				end.state, err = t.Device.WaitForBoot(ctx, "", t.Poll)
				return end, err
			}
		}
		select {
		case <-ctx.Done():
			return end, errors.Join(fmt.Errorf("the operation did not finish in time, last status %q", status), last, lastWatch)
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
