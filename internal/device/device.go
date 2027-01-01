// Package device talks to the device under test over SSH.
package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const firmwareTopic = "te/device/main///cmd/firmware_update/"

// Device is reached with the ssh program, so ~/.ssh/config applies.
type Device struct {
	// Target is what ssh connects to, for example root@192.168.1.50.
	Target string
	// SSH is the command line up to the target. Tests replace it.
	SSH []string
	// Expected is the serial number. Without it, State accepts any device.
	Expected string
	// Locate searches for the device when it is away for long, and returns the new Target. The
	// address can change at every restart, for example because a new system asks DHCP with a new id.
	Locate func(ctx context.Context) (string, error)

	lost, searched time.Time
}

// patience is how long a device may be away before a search starts, and the pause between two
// searches. A normal restart is faster.
const patience = 90 * time.Second

// New returns a device. Without a user in the target, it logs in as root. Its own logins
// neither check nor store host keys, because flashing gives the device new ones.
func New(target string) *Device {
	if !strings.Contains(target, "@") {
		target = "root@" + target
	}
	return &Device{Target: target, SSH: []string{
		"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=2", "-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR",
		// The address may belong to another computer meanwhile, so it gets nothing of this one.
		"-o", "ForwardAgent=no", "-o", "ForwardX11=no", "-o", "ClearAllForwardings=yes",
	}}
}

// asRoot runs the script from stdin as root. Raspberry Pi OS has a normal user with sudo.
const asRoot = `[ "$(id -u)" = 0 ] && exec sh -s; exec sudo -n sh -s`

// Run executes a shell script as root on the device and returns its output.
func (d *Device) Run(ctx context.Context, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return d.RunLong(ctx, script)
}

// RunLong is like Run, but only ctx limits the time.
func (d *Device) RunLong(ctx context.Context, script string) (string, error) {
	args := append(append([]string{}, d.SSH[1:]...), d.Target, asRoot)
	cmd := exec.CommandContext(ctx, d.SSH[0], args...)
	// The script goes through stdin, so the login shell of the device never parses it.
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ssh %s: %w: %s", d.Target, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// State identifies the device, the current boot and the slot it runs from.
type State struct {
	Serial string
	BootID string
	Slot   string
}

// serialScript prints the serial number. Simulated devices have no device tree.
const serialScript = `if [ -s /proc/device-tree/serial-number ]; then
    tr -d '\0' </proc/device-tree/serial-number; echo
else
    cat /sys/class/dmi/id/product_serial
fi`

// stateScript prints serial, boot id and slot. The slot is A or B for every update tool.
const stateScript = `set -e
` + serialScript + `
cat /proc/sys/kernel/random/boot_id
if command -v rugix-ctrl >/dev/null; then
    rugix-ctrl system info --json | jq -r .boot.activeGroup | tr '[:lower:]' '[:upper:]'
elif command -v rauc >/dev/null; then
    eval "$(rauc status --output-format=shell)"
    echo "$RAUC_SYSTEM_BOOTED_BOOTNAME"
elif command -v mender-update >/dev/null || command -v mender >/dev/null; then
    case "$(awk '$2 == "/" { print $1 }' /proc/mounts | tail -n 1)" in
        */mmcblk0p2) echo A ;;
        */mmcblk0p3) echo B ;;
    esac
fi
`

// State reads the current state. If the device is not at its address any more, it is searched.
func (d *Device) State(ctx context.Context) (State, error) {
	state, err := d.state(ctx)
	other := err == nil && d.Expected != "" && !strings.EqualFold(state.Serial, d.Expected)
	if err == nil && !other {
		d.lost = time.Time{}
		return state, nil
	}
	if other {
		err = fmt.Errorf("%s is another device now (serial %s)", d.Target, state.Serial)
	}
	now := time.Now()
	if d.lost.IsZero() {
		d.lost = now
	}
	if d.Locate == nil || !other && (!unreachable(err) || now.Sub(d.lost) < patience) || now.Sub(d.searched) < patience {
		return State{}, err
	}
	target, searchErr := d.Locate(ctx)
	d.searched = time.Now()
	if searchErr != nil || target == d.Target {
		return State{}, err
	}
	d.Target, d.lost = target, time.Time{}
	return d.state(ctx)
}

// unreachable tells a failed connection or login from a failed script.
func unreachable(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 255
}

func (d *Device) state(ctx context.Context) (State, error) {
	out, err := d.Run(ctx, stateScript)
	if err != nil {
		return State{}, err
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 3 || (lines[2] != "A" && lines[2] != "B") {
		return State{}, fmt.Errorf("can't tell the active slot, is this a RAUC, Mender or Rugix image? Got %q", out)
	}
	return State{Serial: lines[0], BootID: lines[1], Slot: lines[2]}, nil
}

// Serial reads the serial number. Unlike State it works on any Linux system on the device.
func (d *Device) Serial(ctx context.Context) (string, error) {
	return d.Run(ctx, serialScript)
}

const rebootScript = "nohup sh -c 'sleep 1; reboot' >/dev/null 2>&1 &\n"

// Reboot asks for a restart and does not wait for it.
func (d *Device) Reboot(ctx context.Context) error {
	_, err := d.Run(ctx, rebootScript)
	return err
}

// WaitForBoot waits for a boot other than the given one. Use an empty id to accept any boot.
func (d *Device) WaitForBoot(ctx context.Context, oldBootID string, poll time.Duration) (State, error) {
	var last error
	for {
		state, err := d.State(ctx)
		if err == nil && state.BootID != oldBootID {
			return state, nil
		}
		if err == nil {
			err = errors.New("the device has not restarted yet")
		}
		if ctx.Err() == nil {
			// Shown at once, because some reasons, such as a refused login, never go away by waiting.
			if last == nil || last.Error() != err.Error() {
				log.Printf("device: not ready: %v", err)
			}
			last = err
		}
		select {
		case <-ctx.Done():
			return State{}, fmt.Errorf("the device did not come back: %w", last)
		case <-time.After(poll):
		}
	}
}

// Update is a firmware_update command of thin-edge.io.
type Update struct {
	ID      string `json:"-"`
	Status  string `json:"status"`
	Name    string `json:"name"`
	Version string `json:"version"`
	URL     string `json:"remoteUrl"`
	Reason  string `json:"reason,omitempty"`
}

// StartUpdate hands the update to the tedge-agent on the device, as a cloud operation would.
func (d *Device) StartUpdate(ctx context.Context, u Update) error {
	u.Status = "init"
	payload, err := json.Marshal(u)
	if err != nil {
		return err
	}
	_, err = d.Run(ctx, fmt.Sprintf("set -e\ntedge mqtt pub --retain --qos 1 %s %s\n",
		Quote(firmwareTopic+u.ID), Quote(string(payload))))
	return err
}

// UpdateStatus reads the progress of an update.
func (d *Device) UpdateStatus(ctx context.Context, id string) (Update, error) {
	out, err := d.Run(ctx, fmt.Sprintf("tedge mqtt sub --no-topic --retained-only --count 1 --duration 5s %s", Quote(firmwareTopic+id)))
	if err != nil {
		return Update{}, err
	}
	if out == "" {
		return Update{}, errors.New("the device has no status for this update")
	}
	u := Update{ID: id}
	if err := json.Unmarshal([]byte(out), &u); err != nil {
		return Update{}, fmt.Errorf("read update status %s: %w", strconv.Quote(out), err)
	}
	return u, nil
}

// Quote makes a text safe to use in a shell script.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
