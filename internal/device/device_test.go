package device

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	for _, name := range []string{"awk", "cat", "id", "jq", "sh", "sleep", "sudo", "tail", "tr"} {
		if path, err := exec.LookPath(name); err == nil && fakes[name] == "" {
			if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return &Device{Target: "ignored", SSH: []string{"sh", "-c", `PATH="` + dir + `" exec sh -s`}}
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
			// This computer may be a Mac, without a device tree and /proc.
			script := strings.NewReplacer("tr -d '\\0' </proc/device-tree/serial-number; echo", "echo serial",
				"cat /proc/sys/kernel/random/boot_id", "echo boot").Replace(stateScript)
			out, err := local(t, tc.fakes).Run(context.Background(), script)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(out, "\n")
			if len(lines) != 3 || lines[0] != "serial" || lines[1] != "boot" || lines[2] != tc.want {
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

func TestWaitShowsWhyTheDeviceIsNotReady(t *testing.T) {
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	d := &Device{Target: "pi", SSH: []string{"sh", "-c", "echo Permission denied >&2; exit 255"}}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := d.WaitForBoot(ctx, "", 20*time.Millisecond); err == nil {
		t.Error("no error")
	}
	if n := strings.Count(out.String(), "Permission denied"); n != 1 {
		t.Errorf("reason shown %d times, want 1: %s", n, out.String())
	}
}

func TestLogsInAsRootByDefault(t *testing.T) {
	for target, want := range map[string]string{"192.168.1.50": "root@192.168.1.50", "pi@host": "pi@host"} {
		if got := New(target).Target; got != want {
			t.Errorf("New(%q).Target = %q, want %q", target, got, want)
		}
	}
}

func TestSearchesADeviceThatLeftItsAddress(t *testing.T) {
	states := map[string]string{"old": "exit 255", "other": `printf 'zzz\n1\nA\n'`, "new": `printf 'abc\n1\nA\n'`, "broken": "exit 1"}
	for name, tc := range map[string]struct {
		target   string
		away     time.Duration
		searches int
	}{
		"restarting":            {"old", time.Second, 0},
		"away for long":         {"old", 2 * patience, 1},
		"another device there":  {"other", 0, 1},
		"there, but not usable": {"broken", 2 * patience, 0},
	} {
		t.Run(name, func(t *testing.T) {
			searches := 0
			d := &Device{Target: tc.target, Expected: "ABC", lost: time.Now().Add(-tc.away),
				SSH: []string{"sh", "-c", `case $0 in
old) ` + states["old"] + `;; other) ` + states["other"] + `;; new) ` + states["new"] + `;; *) ` + states["broken"] + `;; esac`}}
			d.Locate = func(context.Context) (string, error) { searches++; return "new", nil }
			state, err := d.State(context.Background())
			if searches != tc.searches || (err == nil) != (tc.searches > 0) || err == nil && state.Serial != "abc" {
				t.Errorf("%d searches, state %+v, %v", searches, state, err)
			}
		})
	}
}
