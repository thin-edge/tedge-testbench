package abtest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/cloud"
	"github.com/thin-edge/tedge-testbench/internal/device"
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
	path              []string // slots after the next restarts
	updating          bool
	host              string // address of Cumulocity on the device
	keepsAddress      bool   // in the new slot, whatever was set before
}

func (d *cloudDevice) Run(_ context.Context, script string) (string, error) {
	d.scripts = append(d.scripts, script)
	switch {
	case strings.Contains(script, "tiny-edge --check\nelse"):
		return d.settings, nil
	case strings.Contains(script, "registration-url"):
		return d.address, nil
	case script == breakAddress:
		d.host = noCloud
	case script == readAddress:
		if d.keepsAddress {
			return "example.com", nil
		}
		return d.host, nil
	case strings.HasSuffix(script, reconnect):
		d.host = "example.com"
	case strings.Contains(script, "%!"):
		panic(script)
	case strings.HasPrefix(script, "host='example.com'\nif command"):
		d.host = "example.com"
	case strings.Contains(script, "journalctl"):
		d.log = true
	}
	return "", nil
}

func (d *cloudDevice) State(context.Context) (device.State, error) {
	if d.updating && len(d.path) > 0 {
		d.slot, d.path = d.path[0], d.path[1:]
		d.boots++
	}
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
	status, slot       string   // how the operation ends
	path               []string // slots until then, if not only slot
	reported           string   // version in Cumulocity
	newlyReported      string   // the same after the operation, if it changes
	cancelled, created bool
	needsHost          bool // the operation only ends after the address is right again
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
	if c.created && c.newlyReported != "" {
		d.Firmware.Version = c.newlyReported
	}
	return d, nil
}

func (c *fakeCloud) CancelOld(context.Context, string) error {
	c.cancelled = !c.created
	return nil
}

func (c *fakeCloud) Update(_ context.Context, _ string, f cloud.Firmware) (cloud.Operation, error) {
	c.sent, c.created, c.device.updating = f, true, true
	if c.slot != c.device.slot {
		c.device.path = []string{c.slot}
	}
	if c.path != nil {
		c.device.path = c.path
	}
	return cloud.Operation{ID: "5"}, nil
}

func (c *fakeCloud) Operation(context.Context, string) (cloud.Operation, error) {
	if len(c.device.path) > 0 || c.needsHost && c.device.host == noCloud {
		return cloud.Operation{ID: "5", Status: "EXECUTING"}, nil
	}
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
		"thin-edge.io":       {"thin-edge", "", "1.1.0", good, "testbench-abc", "testbench", ""},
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
			err := testCloud(d, &c, tc.version).Run(context.Background(), "update")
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

func testCloud(d *cloudDevice, c *fakeCloud, version string) CloudTest {
	return CloudTest{Test: Test{Device: d, BundleURL: "https://example.com/x", Poll: time.Millisecond},
		Cloud: c, Version: version, DamagedURL: "https://example.com/damaged"}
}

func TestFailedCloudUpdates(t *testing.T) {
	back := []string{"B", "A"}
	for name, tc := range map[string]struct {
		scenario     string
		cloud        fakeCloud
		keepsAddress bool
		want         string
	}{
		"damaged bundle is refused":       {"damaged", fakeCloud{status: "FAILED", slot: "A"}, false, ""},
		"damaged bundle is installed":     {"damaged", fakeCloud{status: "SUCCESSFUL", slot: "B"}, false, "started the new slot"},
		"damaged bundle is started":       {"damaged", fakeCloud{status: "FAILED", slot: "A", path: back}, false, "started the new slot"},
		"damaged bundle is not noticed":   {"damaged", fakeCloud{status: "SUCCESSFUL", slot: "A"}, false, "the operation is SUCCESSFUL"},
		"failed version is shown":         {"damaged", fakeCloud{status: "FAILED", slot: "A", newlyReported: "1.1.0"}, false, "shows version 1.1.0"},
		"unreachable and rolled back":     {"unreachable", fakeCloud{status: "FAILED", slot: "A", path: back, needsHost: true}, false, ""},
		"unreachable, but never tried":    {"unreachable", fakeCloud{status: "FAILED", slot: "A"}, false, "never ran the new slot"},
		"unreachable, but kept":           {"unreachable", fakeCloud{status: "SUCCESSFUL", slot: "B"}, false, "the operation is SUCCESSFUL"},
		"unreachable, but stays":          {"unreachable", fakeCloud{status: "FAILED", slot: "B"}, false, "runs from slot B"},
		"new slot has another address":    {"unreachable", fakeCloud{status: "FAILED", slot: "A", path: back}, true, `address "example.com"`},
		"unreachable, but no report back": {"unreachable", fakeCloud{status: "EXECUTING", slot: "A", path: back}, false, "did not finish in time"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			d := &cloudDevice{settings: tinyEdgeCheck, slot: "A", host: "example.com", keepsAddress: tc.keepsAddress}
			c := tc.cloud
			c.device = d
			err := testCloud(d, &c, "1.1.0").Run(ctx, tc.scenario)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if d.host != "example.com" {
				t.Errorf("the device keeps the address %s", d.host)
			}
			if damaged := c.sent.URL == "https://example.com/damaged"; damaged != (tc.scenario == "damaged") {
				t.Errorf("sent %+v", c.sent)
			}
		})
	}
}
