package abtest

import (
	"context"
	"strings"
	"testing"
	"time"

	"pi-ab-lab/internal/cloud"
	"pi-ab-lab/internal/device"
)

const tinyEdgeCheck = `tiny-edge 0.11.0 (tedge 1)
agent.state_dir = /data/tiny-edge
device.id = tiny-1
firmware.name = poky (Cumulocity's firmware name must match)
firmware.version = 1.0.0 (Cumulocity's firmware version must match)`

// cloudDevice switches the slot as soon as the operation exists.
type cloudDevice struct {
	fakeDevice
	settings, address string
	slot              string
	boots             int
	log               bool
}

func (d *cloudDevice) Run(_ context.Context, script string) (string, error) {
	d.scripts = append(d.scripts, script)
	switch {
	case strings.Contains(script, "tiny-edge --check\nelse"):
		return d.settings, nil
	case strings.Contains(script, "registration-url"):
		return d.address, nil
	case strings.Contains(script, "journalctl"):
		d.log = true
	}
	return "", nil
}

func (d *cloudDevice) State(context.Context) (device.State, error) {
	return device.State{Serial: "abc", Slot: d.slot, BootID: string(rune('a' + d.boots))}, nil
}

func (d *cloudDevice) WaitForBoot(ctx context.Context, _ string, _ time.Duration) (device.State, error) {
	d.boots++
	return d.State(ctx)
}

type fakeCloud struct {
	device             *cloudDevice
	registered         string
	sent               cloud.Firmware
	status, slot       string // how the operation ends
	reported           string // version in Cumulocity afterwards
	cancelled, created bool
}

func (c *fakeCloud) Host() string { return "example.com" }

func (c *fakeCloud) Register(_ context.Context, id, password string) error {
	if password == "" {
		panic("no password")
	}
	c.registered = id
	return nil
}

func (c *fakeCloud) Device(_ context.Context, id string) (*cloud.Device, error) {
	d := &cloud.Device{ID: "9", Supported: []string{"c8y_Restart", "c8y_Firmware"}}
	d.Firmware.Version = c.reported
	return d, nil
}

func (c *fakeCloud) CancelOld(context.Context, string) error {
	c.cancelled = !c.created
	return nil
}

func (c *fakeCloud) Update(_ context.Context, _ string, f cloud.Firmware) (cloud.Operation, error) {
	c.sent, c.created, c.device.slot = f, true, c.slot
	return cloud.Operation{ID: "5"}, nil
}

func (c *fakeCloud) Operation(context.Context, string) (cloud.Operation, error) {
	return cloud.Operation{ID: "5", Status: c.status, FailureReason: "the reason"}, nil
}

func TestCloudUpdate(t *testing.T) {
	const address = "https://example.com/apps/devicemanagement/index.html#/deviceregistration?externalId=tiny-1&one-time-password=s3cret"
	good := fakeCloud{status: "SUCCESSFUL", slot: "B", reported: "1.1.0"}
	for name, tc := range map[string]struct {
		settings, address, version string
		cloud                      fakeCloud
		registered, firmware, want string
	}{
		"thin-edge.io":       {"thin-edge", "", "1.1.0", good, "ab-lab-abc", "ab-lab", ""},
		"tiny-edge":          {tinyEdgeCheck, address, "1.1.0", good, "tiny-1", "poky", ""},
		"already registered": {tinyEdgeCheck, "", "1.1.0", good, "", "poky", ""},
		"same version":       {tinyEdgeCheck, address, "1.0.0", good, "tiny-1", "", "already runs version 1.0.0"},
		"operation fails":    {tinyEdgeCheck, address, "1.1.0", fakeCloud{status: "FAILED", slot: "A"}, "tiny-1", "poky", "the reason"},
		"slot not switched":  {tinyEdgeCheck, address, "1.1.0", fakeCloud{status: "SUCCESSFUL", slot: "A"}, "tiny-1", "poky", "still runs from slot A"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &cloudDevice{settings: tc.settings, address: tc.address, slot: "A"}
			c := tc.cloud
			c.device = d
			err := Test{Device: d, BundleURL: "https://example.com/x", Poll: time.Millisecond}.CloudUpdate(context.Background(), &c, tc.version)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if c.registered != tc.registered || c.sent.Name != tc.firmware {
				t.Errorf("registered %q, firmware %+v", c.registered, c.sent)
			}
			if c.created && !c.cancelled {
				t.Error("old operations were not ended before the new one")
			}
			if tc.want == "the reason" && !d.log {
				t.Error("the log of the device was not shown")
			}
		})
	}
}

func TestRegistrationErrorHidesThePassword(t *testing.T) {
	_, _, err := parseRegistration("https://example.com/#/x?one-time-password=s3cret")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("err = %v", err)
	}
}
