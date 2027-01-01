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
	l := List{"rpi5-abcd": {}}
	for _, tc := range []struct{ model, serial, want string }{
		{"Raspberry Pi 4 Model B Rev 1.4", "100000001234ABCD", "rpi4-abcd"},
		{"Raspberry Pi Compute Module 4 Rev 1.0", "12", "cm4-12"},
		{"Raspberry Pi 5 Model B", "99abcd", "rpi5-99abcd"},
		{"Raspberry Pi Model B Rev 2", "100e", "rpi1-100e"},
		{"Raspberry Pi Zero 2 W Rev 1.0", "b412", "rpizero2-b412"},
		{"Raspberry Pi 400 Rev 1.0", "1", "rpi400-1"},
		{"StarFive VisionFive 2", "x-0001", "device-0001"},
	} {
		if got := l.NewName(tc.model, tc.serial); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.model, got, tc.want)
		}
	}
}
