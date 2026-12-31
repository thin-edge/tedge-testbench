package device

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// local runs the scripts on this computer, with fake versions of the given commands. PATH holds
// only the fakes and the basic tools, so that an update tool of this computer is never found.
func local(t *testing.T, fakes map[string]string) *Device {
	t.Helper()
	dir := t.TempDir()
	for name, script := range fakes {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &Device{Target: "ignored", SSH: []string{"sh", "-c", `PATH="` + dir + `:$PATH" exec sh -s`}}
}

func TestReadsSlotOfEachUpdateTool(t *testing.T) {
	for name, tc := range map[string]struct {
		fakes map[string]string
		want  string
	}{
		"rauc":   {map[string]string{"rauc": `echo "RAUC_SYSTEM_BOOTED_BOOTNAME='B'"`}, "B"},
		"rugix":  {map[string]string{"rugix-ctrl": `echo '{"boot":{"activeGroup":"a","defaultGroup":"b"}}'`}, "A"},
		"mender": {map[string]string{"mender-update": "", "awk": `echo /dev/mmcblk0p3`}, "B"},
	} {
		t.Run(name, func(t *testing.T) {
			// This computer has no device tree.
			script := strings.Replace(stateScript, "tr -d '\\0' </proc/device-tree/serial-number; echo", "echo serial", 1)
			out, err := local(t, tc.fakes).Run(context.Background(), script)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(out, "\n")
			if len(lines) != 3 || lines[0] != "serial" || lines[2] != tc.want {
				t.Errorf("output = %q, want slot %s", out, tc.want)
			}
		})
	}
}

func TestUpdateRoundTrip(t *testing.T) {
	store := filepath.Join(t.TempDir(), "retained")
	d := local(t, map[string]string{"tedge": `
if [ "$2" = pub ]; then printf '%s\n' "$7" >'` + store + `'; else cat '` + store + `'; fi`})
	ctx := context.Background()
	want := Update{ID: "1", Name: "it's a test", Version: "1.0.0", URL: "http://host/bundle/x.raucb"}
	if err := d.StartUpdate(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := d.UpdateStatus(ctx, "1")
	want.Status = "init"
	if err != nil || got != want {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestFailedScriptReportsItsOutput(t *testing.T) {
	_, err := local(t, nil).Run(context.Background(), "echo what went wrong >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "what went wrong") {
		t.Errorf("err = %v", err)
	}
}
