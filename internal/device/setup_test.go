package device

import (
	"strings"
	"testing"
)

func TestSetsNetworkStartAndKeepsOtherSettings(t *testing.T) {
	got, changed := MergeBootloader("[all]\nBOOT_UART=1\nBOOT_ORDER=0xf41\nTFTP_IP=MAC_ADDRESS\n[pi5]\nPSU_MAX_CURRENT=5000", "192.168.1.10")
	want := "[all]\nBOOT_UART=1\n[pi5]\nPSU_MAX_CURRENT=5000\n\n[all]\nBOOT_ORDER=0xf12\nTFTP_IP=192.168.1.10\nBOOT_WATCHDOG_TIMEOUT=120\n"
	if !changed || got != want {
		t.Errorf("changed = %v, got:\n%s", changed, got)
	}
	if _, changed := MergeBootloader(got, "192.168.1.10"); changed {
		t.Error("the finished settings are changed again")
	}
	if _, changed := MergeBootloader(got, "192.168.1.11"); !changed {
		t.Error("a new address of the computer is ignored")
	}
}

func TestSettingsForOneModelOnlyDoNotCount(t *testing.T) {
	current := "[pi5]\nBOOT_ORDER=0xf12\nTFTP_IP=192.168.1.10\nBOOT_WATCHDOG_TIMEOUT=120"
	if _, changed := MergeBootloader(current, "192.168.1.10"); !changed {
		t.Error("settings in the [pi5] section were accepted")
	}
}

func TestRefusesDevicesThatCanNotBeSetUp(t *testing.T) {
	for name, tc := range map[string]struct{ out, want string }{
		"other model": {"Raspberry Pi 3 Model B\nserial\nboot\n10.0.0.2\nBOOT_UART=0", "only Raspberry Pi 4 and 5"},
		"no cable":    {"Raspberry Pi 4 Model B Rev 1.4\nserial\nboot\n\nBOOT_UART=0", "network cable"},
	} {
		if _, err := parseInfo(tc.out); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	info, err := parseInfo("Raspberry Pi 4 Model B Rev 1.4\nserial\nboot\n10.0.0.2\n[all]\nBOOT_UART=0")
	if err != nil || info.Address != "10.0.0.2" || info.Bootloader != "[all]\nBOOT_UART=0" {
		t.Errorf("info = %+v, %v", info, err)
	}
}
