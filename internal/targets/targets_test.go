package targets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeepsTargetsInAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "targets.yaml")
	want := Target{Model: "Raspberry Pi 4", Serial: "100", Address: "192.0.2.5", User: "pi", Host: "192.0.2.1", Variant: "x"}
	if err := Change(file, func(l List) error { l["rpi4"] = want; return nil }); err != nil {
		t.Fatal(err)
	}
	// Would be read as a number without quotes.
	if err := Change(file, func(l List) error { l["rpi5"] = Target{Serial: "1e10"}; return nil }); err != nil {
		t.Fatal(err)
	}
	l, err := Load(file)
	if err != nil || l["rpi4"] != want || l["rpi5"].Serial != "1e10" || l.BySerial("1E10") != "rpi5" {
		t.Errorf("got %+v, %v", l, err)
	}
}

func TestRefusesAmbiguousFiles(t *testing.T) {
	for content, want := range map[string]string{
		"targets: {a: {serial: x1}, b: {serial: X1}}": "same serial number",
		"targets: {a: {address: 192.0.2.1}}":          "no serial number",
	} {
		file := filepath.Join(t.TempDir(), "targets.yaml")
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(file); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", content, err)
		}
	}
}

func TestChoosesOnlyDevicesThatAreSetUp(t *testing.T) {
	l := List{"found": {Serial: "1"}, "ready": {Serial: "2", Host: "192.0.2.1"}}
	for _, tc := range []struct{ name, want, err string }{
		{"", "ready", ""}, {"found", "found", ""}, {"other", "", "unknown target"},
	} {
		got, err := l.Choose(tc.name)
		if got != tc.want || (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: got %q, %v", tc.name, got, err)
		}
	}
	delete(l, "ready")
	if _, err := l.Choose(""); err == nil {
		t.Error("took a device that is not set up")
	}
	l["a"], l["b"] = Target{Host: "x"}, Target{Host: "x"}
	if _, err := l.Choose(""); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Errorf("err = %v", err)
	}
}

func TestMakesUpNames(t *testing.T) {
	l := List{"raspberry-pi-5-model-b-abcd": {}, "gateway": {}}
	for _, tc := range []struct{ hostname, model, mac, serial, want string }{
		{"raspberrypi", "Raspberry Pi 4 Model B Rev 1.4", "", "100000001234ABCD", "raspberry-pi-4-model-b-abcd"},
		{"raspberrypi", "Raspberry Pi Model B Rev 2", "", "100e", "raspberry-pi-model-b-100e"},
		{"raspberrypi", "Raspberry Pi Zero 2 W Rev 1.0", "", "b412", "raspberry-pi-zero-2-w-b412"},
		{"raspberrypi", "Raspberry Pi 5 Model B Rev 1.0", "", "99abcd", "raspberry-pi-5-model-b-99abcd"}, // The short one is taken
		{"raspberrypi", "StarFive VisionFive 2 v1.3B", "", "x-0001", "starfive-visionfive-2-v1-3b-0001"},
		{"", "", "", "12", "device-12"},
		{"rpi4-dca632000001", "Raspberry Pi 4 Model B Rev 1.4", "", "cc9f", "rpi4-dca632000001"},
		{"gateway", "Raspberry Pi 4 Model B Rev 1.4", "", "cc9f", "gateway-cc9f"}, // Two devices have this name
		{"raspberrypi-armv8", "Raspberry Pi 4 Model B Rev 1.1", "DC:a6:32:00:00:01", "cc9f", "rpi4-dca632000001"},
		{"raspberrypi", "Raspberry Pi Model B Rev 2", "b8:27:eb:00:00:01", "100e", "rpi1-b827eb000001"},
		{"", "Raspberry Pi Zero 2 W Rev 1.0", "b8:27:eb:00:00:01", "b412", "rpizero2-b827eb000001"},
		{"", "Raspberry Pi Compute Module 4 Rev 1.0", "b8:27:eb:00:00:01", "1", "cm4-b827eb000001"},
	} {
		if got := l.NewName(tc.hostname, tc.model, tc.mac, tc.serial); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.hostname+" "+tc.model, got, tc.want)
		}
	}
}
